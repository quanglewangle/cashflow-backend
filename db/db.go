package db

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"time"

	_ "github.com/lib/pq"
)

var database *sql.DB
var dbOpen bool

// OpenDatabase connects to the "cashflow" Postgres database. Same approach
// as qrzlook: peer auth over the local unix socket, no password needed.
// Override with CASHFLOW_DB_DSN for testing against a different instance.
func OpenDatabase() {
	if dbOpen {
		return
	}
	dsn := os.Getenv("CASHFLOW_DB_DSN")
	if dsn == "" {
		dsn = "host=/var/run/postgresql dbname=cashflow user=peter sslmode=disable"
	}
	var err error
	database, err = sql.Open("postgres", dsn)
	if err != nil {
		fmt.Println("db open error:", err)
		return
	}
	if err := database.Ping(); err != nil {
		fmt.Println("db ping error:", err)
		return
	}
	dbOpen = true
}

// ---- Models ----

type Category struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	ItemType  string `json:"item_type"` // income | expense | savings
	SortOrder int    `json:"sort_order"`
	ParentID  *int64 `json:"parent_id"` // null = top-level
}

type CreditCard struct {
	ID                    int64  `json:"id"`
	Name                  string `json:"name"`
	StatementDay          int    `json:"statement_day"`
	PaymentDueDay         int    `json:"payment_due_day"`
	PaymentDueMonthOffset int    `json:"payment_due_month_offset"`
	// CarriesBalance: false (default) means the card is paid off in full
	// each cycle (payment reconstructed from checkpoints/purchases); true
	// means a fixed installment against a revolving balance -- see
	// sumPurchasesForPeriod/recalculateCardEntry/CurrentCardBalance.
	CarriesBalance bool `json:"carries_balance"`
}

type CardPurchase struct {
	ID                  int64     `json:"id"`
	CreditCardID        int64     `json:"credit_card_id"`
	Description         string    `json:"description"`
	Amount              float64   `json:"amount"`
	PurchaseDate        time.Time `json:"purchase_date"`
	RecurringPurchaseID *int64    `json:"recurring_purchase_id"`
	CategoryID          *int64    `json:"category_id"`
}

// The template for a card subscription (Netflix, etc.) -- generates
// card_purchases (see generateRecurringCardPurchases) rather than entries
// directly, so its cost still goes through the normal statement-cycle
// attribution like any other purchase on the card.
type RecurringCardPurchase struct {
	ID           int64   `json:"id"`
	CreditCardID int64   `json:"credit_card_id"`
	Description  string  `json:"description"`
	Amount       float64 `json:"amount"`
	Frequency    string  `json:"frequency"` // monthly | annual | irregular
	DayOfMonth   int     `json:"day_of_month"`
	TargetMonth  *int    `json:"target_month"` // annual only
	Active       bool    `json:"active"`
}

type RecurringItem struct {
	ID            int64    `json:"id"`
	CategoryID    int64    `json:"category_id"`
	Name          string   `json:"name"`
	ItemType      string   `json:"item_type"`
	Frequency     string   `json:"frequency"` // monthly | three_monthly | annual | irregular | four_weekly | weekly
	DefaultAmount *float64 `json:"default_amount"`
	DueDay        *int     `json:"due_day"`
	TargetMonth   *int     `json:"target_month"`
	AnchorDate    *string  `json:"anchor_date"` // ISO date "YYYY-MM-DD"; monthly: don't generate before this month; four_weekly/weekly: reference occurrence
	CreditCardID  *int64   `json:"credit_card_id"`
	Active        bool     `json:"active"`
	Notes         *string  `json:"notes"`
	// SundriesAmount/SundriesDecayPerWeek: for a card-linked monthly item,
	// having both set makes GeneratePeriodEntries auto-create a decaying
	// one-off "sundries" buffer (see migration 016) for this card, tagged to
	// this period, alongside the item's own entry -- the automatic version
	// of the manual workflow described in the user manual. Nil (the default)
	// means don't auto-generate one; the manual workflow is unaffected.
	SundriesAmount       *float64 `json:"sundries_amount"`
	SundriesDecayPerWeek *float64 `json:"sundries_decay_per_week"`
}

type Entry struct {
	ID              int64      `json:"id"`
	RecurringItemID *int64     `json:"recurring_item_id"`
	CategoryID      int64      `json:"category_id"`
	PeriodYear      int        `json:"period_year"`
	PeriodMonth     int        `json:"period_month"`
	Name            string     `json:"name"`
	ItemType        string     `json:"item_type"`
	PlannedAmount   float64    `json:"planned_amount"`
	ActualAmount    *float64   `json:"actual_amount"`
	Status          string     `json:"status"` // planned | incurred
	CreditCardID    *int64     `json:"credit_card_id"`
	DueDay          *int       `json:"due_day"`
	DecayPerWeek    *float64   `json:"decay_per_week"`
	DecayStartDate  *time.Time `json:"decay_start_date"`
	// DecayEndDate, when set, makes decay count back from this date (to zero
	// on it) rather than forward from DecayStartDate -- set on auto-sundries
	// buffers to their statement close (see migration 020).
	DecayEndDate *time.Time `json:"decay_end_date"`
	// AutoSundries is true for a decaying one-off buffer GeneratePeriodEntries
	// created automatically from a recurring item's sundries_amount, rather
	// than one added by hand (see migration 016).
	AutoSundries bool `json:"auto_sundries"`
	// DecayPerDay, with DecayEndDate, makes the entry count back to zero a
	// day at a time instead of a week at a time -- set on holiday buffers
	// (see migration 021), which HolidayID ties back to their holiday.
	DecayPerDay *float64 `json:"decay_per_day"`
	HolidayID   *int64   `json:"holiday_id"`
	// IncurredDate is when this entry actually became incurred (paid/received) --
	// defaults to today if the client omits it on the planned->incurred
	// transition, but the client may set it explicitly (e.g. a bank payment
	// notification's own date, or a backdated manual entry) so a checkpoint
	// taken between that real date and the entry's due_day doesn't double-count
	// it -- see periodNetFrom/periodMinBalance and sumUnpaidPriorCardBills.
	IncurredDate *time.Time `json:"incurred_date"`
	// SavingsAccountID tags this entry as a transfer between cash and a
	// savings account: into it for item_type savings, out of it for income.
	// A savings entry with none given is tagged with the first account by a
	// DB trigger (migration 019); an expense entry never carries one.
	SavingsAccountID *int64 `json:"savings_account_id"`
	// EffectiveAmount is PlannedAmount with any decay applied as of now --
	// computed at read time, never stored. Client display/balance math
	// should prefer this over PlannedAmount; edit dialogs should still
	// show PlannedAmount, the undecayed original.
	EffectiveAmount float64 `json:"effective_amount"`
}

// effectiveEntryAmount applies decay_per_week's weekly reduction to
// planned_amount, floored at zero, as of now -- frozen once actual_amount
// is set (a confirmed real amount is never an estimate to decay).
//
// With decayEndDate set (auto-sundries buffers: the statement close), decay
// counts *back* from that date instead of forward from decayStartDate, so
// the steps land a whole number of weeks before the statement and the
// buffer reaches zero exactly on it: decay_per_week x whole weeks still
// remaining (rounded up), capped at planned_amount. decayPerDay (holiday
// buffers) does the same a day at a time.
func effectiveEntryAmount(plannedAmount float64, actualAmount *float64, decayPerWeek *float64, decayStartDate *time.Time, decayEndDate *time.Time, decayPerDay *float64) float64 {
	if actualAmount != nil {
		return *actualAmount
	}
	if decayPerDay != nil && decayEndDate != nil {
		return countBackDailyAmount(plannedAmount, *decayPerDay, *decayEndDate, time.Now())
	}
	if decayPerWeek == nil {
		return plannedAmount
	}
	if decayEndDate != nil {
		return countBackAmount(plannedAmount, *decayPerWeek, *decayEndDate, time.Now())
	}
	if decayStartDate == nil {
		return plannedAmount
	}
	weeksElapsed := int(time.Since(*decayStartDate).Hours() / 24 / 7)
	if weeksElapsed < 0 {
		weeksElapsed = 0
	}
	amount := plannedAmount - *decayPerWeek*float64(weeksElapsed)
	if amount < 0 {
		amount = 0
	}
	return amount
}

// countBackAmount is effectiveEntryAmount's decay-to-end-date rule, split
// out with an explicit "now" for testing.
func countBackAmount(plannedAmount, decayPerWeek float64, end, now time.Time) float64 {
	if !now.Before(end) {
		return 0
	}
	weeksLeft := math.Ceil(end.Sub(now).Hours() / 24 / 7)
	return math.Min(plannedAmount, decayPerWeek*weeksLeft)
}

// countBackDailyAmount is countBackAmount by the day: decayPerDay x whole
// days still remaining before end (rounded up), capped at plannedAmount.
func countBackDailyAmount(plannedAmount, decayPerDay float64, end, now time.Time) float64 {
	if !now.Before(end) {
		return 0
	}
	daysLeft := math.Ceil(end.Sub(now).Hours() / 24)
	return math.Min(plannedAmount, decayPerDay*daysLeft)
}

type BalanceCheckpoint struct {
	ID          int64   `json:"id"`
	PeriodYear  int     `json:"period_year"`
	PeriodMonth int     `json:"period_month"`
	PeriodDay   int     `json:"period_day"`
	Balance     float64 `json:"balance"`
}

type ForecastSummary struct {
	PeriodYear     int     `json:"period_year"`
	PeriodMonth    int     `json:"period_month"`
	BroughtForward float64 `json:"brought_forward"`
	Income         float64 `json:"income"`
	Expense        float64 `json:"expense"`
	Savings        float64 `json:"savings"`
	CarriedForward float64 `json:"carried_forward"`
}

// ---- Categories ----

func GetCategories() ([]Category, error) {
	rows, err := database.Query(`SELECT id, name, item_type, sort_order, parent_id FROM categories ORDER BY sort_order, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Category
	for rows.Next() {
		var c Category
		if err := rows.Scan(&c.ID, &c.Name, &c.ItemType, &c.SortOrder, &c.ParentID); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

func AddCategory(c Category) (int64, error) {
	var id int64
	err := database.QueryRow(
		`INSERT INTO categories (name, item_type, sort_order, parent_id) VALUES ($1, $2, $3, $4) RETURNING id`,
		c.Name, c.ItemType, c.SortOrder, c.ParentID,
	).Scan(&id)
	return id, err
}

func UpdateCategory(id int64, c Category) error {
	_, err := database.Exec(
		`UPDATE categories SET name=$2, item_type=$3, sort_order=$4, parent_id=$5 WHERE id=$1`,
		id, c.Name, c.ItemType, c.SortOrder, c.ParentID,
	)
	return err
}

// ---- Credit cards ----

func GetCreditCards() ([]CreditCard, error) {
	rows, err := database.Query(`SELECT id, name, statement_day, payment_due_day, payment_due_month_offset, carries_balance FROM credit_cards ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CreditCard
	for rows.Next() {
		var c CreditCard
		if err := rows.Scan(&c.ID, &c.Name, &c.StatementDay, &c.PaymentDueDay, &c.PaymentDueMonthOffset, &c.CarriesBalance); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

func getCreditCard(id int64) (CreditCard, error) {
	var c CreditCard
	err := database.QueryRow(
		`SELECT id, name, statement_day, payment_due_day, payment_due_month_offset, carries_balance FROM credit_cards WHERE id=$1`, id,
	).Scan(&c.ID, &c.Name, &c.StatementDay, &c.PaymentDueDay, &c.PaymentDueMonthOffset, &c.CarriesBalance)
	return c, err
}

func AddCreditCard(c CreditCard) (int64, error) {
	if c.PaymentDueMonthOffset == 0 {
		c.PaymentDueMonthOffset = 1
	}
	var id int64
	err := database.QueryRow(
		`INSERT INTO credit_cards (name, statement_day, payment_due_day, payment_due_month_offset, carries_balance) VALUES ($1, $2, $3, $4, $5) RETURNING id`,
		c.Name, c.StatementDay, c.PaymentDueDay, c.PaymentDueMonthOffset, c.CarriesBalance,
	).Scan(&id)
	return id, err
}

func UpdateCreditCard(id int64, c CreditCard) error {
	if c.PaymentDueMonthOffset == 0 {
		c.PaymentDueMonthOffset = 1
	}

	var oldCarriesBalance bool
	_ = database.QueryRow(`SELECT carries_balance FROM credit_cards WHERE id=$1`, id).Scan(&oldCarriesBalance)

	_, err := database.Exec(
		`UPDATE credit_cards SET name=$2, statement_day=$3, payment_due_day=$4, payment_due_month_offset=$5, carries_balance=$6 WHERE id=$1`,
		id, c.Name, c.StatementDay, c.PaymentDueDay, c.PaymentDueMonthOffset, c.CarriesBalance,
	)
	if err != nil {
		return err
	}

	// carries_balance flips which calculation recalculateCardEntry uses (see
	// sumPurchasesForPeriod), but planned_amount is a stored column only that
	// function writes -- an already-materialized future period won't pick up
	// the new model on its own until something else triggers a recalc. Force
	// it immediately so the switch takes effect right away, not just for
	// periods generated from here on.
	if c.CarriesBalance != oldCarriesBalance {
		if item, found, ferr := recurringItemForCard(id); ferr == nil && found {
			rows, rerr := database.Query(`
				SELECT DISTINCT period_year, period_month FROM entries
				WHERE recurring_item_id = $1 AND actual_amount IS NULL`, item.id)
			if rerr == nil {
				type period struct{ year, month int }
				var periods []period
				for rows.Next() {
					var p period
					if rows.Scan(&p.year, &p.month) == nil {
						periods = append(periods, p)
					}
				}
				rows.Close()
				for _, p := range periods {
					_ = recalculateCardEntry(id, p.year, p.month)
				}
			}
		}
	}

	return nil
}

// ---- Card purchases ----
// Individual purchases on a card, attributed to a payment period (which
// month's bill they land on) using that card's statement_day and
// payment_due_month_offset -- this is the real per-transaction tracking
// requested instead of a flat monthly estimate.

// paymentPeriodFor works out which (year, month) a charge's payment falls
// in: first the statement it lands on, then payment_due_month_offset months
// after that statement's month. A charge made on the statement day itself is
// still pending when that statement is drawn up (they sit pending for a day
// or two), so it lands on the following month's statement -- only charges
// strictly before statement_day make that month's.
func paymentPeriodFor(card CreditCard, chargeDate time.Time) (year, month int) {
	year, month = chargeDate.Year(), int(chargeDate.Month())
	if chargeDate.Day() >= card.StatementDay {
		year, month = nextPeriod(year, month)
	}
	for i := 0; i < card.PaymentDueMonthOffset; i++ {
		year, month = nextPeriod(year, month)
	}
	return year, month
}

// checkpointPaymentPeriod is the payment period a card checkpoint anchors.
// Unlike a charge, a checkpoint dated on the statement day is that
// statement's own closing balance, so it belongs to the bill that statement
// produces -- only a checkpoint strictly after statement_day moves on to the
// next one.
func checkpointPaymentPeriod(card CreditCard, checkpointDate time.Time) (year, month int) {
	year, month = checkpointDate.Year(), int(checkpointDate.Month())
	if checkpointDate.Day() > card.StatementDay {
		year, month = nextPeriod(year, month)
	}
	for i := 0; i < card.PaymentDueMonthOffset; i++ {
		year, month = nextPeriod(year, month)
	}
	return year, month
}

// refundPriorPeriod reports the earlier payment period a refund dated
// refundDate could instead come off: the statement just before the one it
// posts to, whose bill is still awaiting payment until that period's
// payment_due_day. A refund landing in that gap reduces what you need to
// pay to clear the card, so it's netted from that earlier bill rather than
// waiting a whole extra cycle. ok is false once that due date has passed.
func refundPriorPeriod(card CreditCard, refundDate time.Time) (year, month int, ok bool) {
	year, month = prevPeriod(paymentPeriodFor(card, refundDate))
	day := card.PaymentDueDay
	if last := daysInMonth(year, month); day > last {
		day = last
	}
	due := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
	return year, month, !refundDate.After(due)
}

// purchasePaymentPeriod is paymentPeriodFor for a logged card purchase:
// identical, except a refund (negative amount) on a pay-in-full card moves
// back onto the prior bill when it arrives before that bill is due and
// before it's actually been paid (see refundPriorPeriod). Once that bill is
// paid the refund can only show up on the next one, which is what the
// checkpoint netting in sumPurchasesForPeriod then expects.
func purchasePaymentPeriod(card CreditCard, purchaseDate time.Time, amount float64) (year, month int, err error) {
	year, month = paymentPeriodFor(card, purchaseDate)
	if amount >= 0 || card.CarriesBalance {
		return year, month, nil
	}
	py, pm, ok := refundPriorPeriod(card, purchaseDate)
	if !ok {
		return year, month, nil
	}
	item, found, err := recurringItemForCard(card.ID)
	if err != nil || !found {
		return year, month, err
	}
	var status string
	var incurredDate *time.Time
	err = database.QueryRow(`
		SELECT status, incurred_date FROM entries
		WHERE recurring_item_id = $1 AND period_year = $2 AND period_month = $3`,
		item.id, py, pm,
	).Scan(&status, &incurredDate)
	if err == sql.ErrNoRows {
		return year, month, nil
	}
	if err != nil {
		return year, month, err
	}
	if status == "incurred" && (incurredDate == nil || !incurredDate.After(purchaseDate)) {
		return year, month, nil
	}
	return py, pm, nil
}

// priorBillRefundsAfter sums refunds that purchasePaymentPeriod moved onto
// the prior payment period (year, month) but that are dated after
// checkpointDate. sumUnpaidPriorCardBills nets that prior bill out of a
// later checkpoint's balance on the basis that the bill is baked into it --
// but these refunds post after the checkpoint, so they're in the bill and
// not the balance, and must be added back or they'd be counted twice.
func priorBillRefundsAfter(card CreditCard, year, month int, checkpointDate time.Time) (float64, error) {
	rows, err := database.Query(`
		SELECT amount, purchase_date FROM card_purchases
		WHERE credit_card_id = $1 AND amount < 0 AND purchase_date > $2`, card.ID, checkpointDate)
	if err != nil {
		return 0, err
	}
	type refund struct {
		amount float64
		date   time.Time
	}
	var refunds []refund
	for rows.Next() {
		var r refund
		if err := rows.Scan(&r.amount, &r.date); err != nil {
			rows.Close()
			return 0, err
		}
		refunds = append(refunds, r)
	}
	rows.Close()
	var total float64
	for _, r := range refunds {
		py, pm, err := purchasePaymentPeriod(card, r.date, r.amount)
		if err != nil {
			return 0, err
		}
		if py == year && pm == month {
			total += r.amount
		}
	}
	return total, nil
}

// recalculatePurchasePeriod recalculates the payment period a purchase is
// attributed to. A refund moved onto a prior bill also shifts every later
// period of the card, since each nets the prior bill out of its checkpoint
// (see sumUnpaidPriorCardBills), so those are recalculated too.
func recalculatePurchasePeriod(card CreditCard, purchaseDate time.Time, amount float64) error {
	year, month, err := purchasePaymentPeriod(card, purchaseDate, amount)
	if err != nil {
		return err
	}
	if err := recalculateCardEntry(card.ID, year, month); err != nil {
		return err
	}
	if amount >= 0 {
		return nil
	}
	return recalculateLaterCardEntries(card.ID, year, month)
}

// recurringItemForCard finds the (single, expected) monthly recurring item
// that represents this card's payment, so its generated entry can be kept
// in sync with actual purchases -- and so there's a default_amount to fall
// back to for periods nothing has been logged against yet.
type cardRecurringItem struct {
	id            int64
	categoryID    int64
	name          string
	itemType      string
	defaultAmount float64
}

func recurringItemForCard(cardID int64) (item cardRecurringItem, found bool, err error) {
	var amount sql.NullFloat64
	err = database.QueryRow(`
		SELECT id, category_id, name, item_type, default_amount FROM recurring_items
		WHERE credit_card_id = $1 AND frequency = 'monthly' AND active = TRUE
		ORDER BY id LIMIT 1`, cardID,
	).Scan(&item.id, &item.categoryID, &item.name, &item.itemType, &amount)
	if err == sql.ErrNoRows {
		return cardRecurringItem{}, false, nil
	}
	item.defaultAmount = amount.Float64
	return item, err == nil, err
}

// recalculateCardEntry sums this card's logged purchases for (year, month)
// and upserts that total directly into the matching entry's planned_amount
// -- creating the entry itself if needed, scoped to just this one
// (recurring_item_id, year, month). If nothing has been logged for that
// period at all, it falls back to the recurring item's flat default_amount
// estimate instead of forcing the entry to zero -- otherwise a month you
// haven't started tracking purchases for yet would silently look like it
// costs nothing. actual_amount/status (once you've actually paid the bill)
// are always left untouched.
//
// Deliberately does NOT call GeneratePeriodEntries: that generates every
// recurring item AND every card's subscriptions for the period, and
// subscriptions call back into this function for *their own* future
// payment period -- which previously cascaded forward one month at a time,
// forever (a generated subscription recalculates next month's entry, which
// generated that month's subscriptions, recalculating the month after, ...).
// This function only ever touches the single entry it's responsible for.
func recalculateCardEntry(cardID int64, year, month int) error {
	item, found, err := recurringItemForCard(cardID)
	if err != nil {
		return err
	}
	if !found {
		return nil // no recurring item wired to this card -- nothing to keep in sync
	}

	card, err := getCreditCard(cardID)
	if err != nil {
		return err
	}

	// A user can directly overwrite a future period's payment with a what-if
	// guess (see UpdateEntry). That guess sticks -- this function leaves it
	// alone entirely -- until a real checkpoint anchors the period, at which
	// point the checkpoint always wins: the flag is cleared below and normal
	// recalculation resumes. For a carries_balance card, checkpoints don't
	// drive the payment amount at all (see sumPurchasesForPeriod), so they
	// can't clear an override either -- it just sticks for this one period; a
	// fresh period's row is always inserted un-flagged (see the INSERT below),
	// so this is self-limiting rather than stuck forever.
	var manuallySet bool
	_ = database.QueryRow(`
		SELECT manually_set FROM entries WHERE recurring_item_id=$1 AND period_year=$2 AND period_month=$3`,
		item.id, year, month,
	).Scan(&manuallySet)

	if manuallySet {
		if card.CarriesBalance {
			return nil
		}
		_, hasCheckpoint, err := latestCardCheckpointForPeriod(card, year, month)
		if err != nil {
			return err
		}
		if !hasCheckpoint {
			return nil // leave the what-if guess (and any decay on it) untouched
		}
		if _, err := database.Exec(`
			UPDATE entries SET manually_set = FALSE
			WHERE recurring_item_id=$1 AND period_year=$2 AND period_month=$3`,
			item.id, year, month,
		); err != nil {
			return err
		}
	}

	// Each purchase's payment period depends on paymentPeriodFor, which
	// isn't expressible as plain SQL, so sum in Go rather than via SUM().
	total, hasData, oneOffTotal, err := sumPurchasesForPeriod(cardID, year, month)
	if err != nil {
		return err
	}
	if !hasData {
		total = item.defaultAmount
	}
	total += oneOffTotal

	_, err = database.Exec(`
		INSERT INTO entries (recurring_item_id, category_id, period_year, period_month, name, item_type, planned_amount, credit_card_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
		ON CONFLICT (recurring_item_id, period_year, period_month, occurrence_seq) DO UPDATE SET planned_amount = $7`,
		item.id, item.categoryID, year, month, item.name, item.itemType, total, cardID,
	)
	return err
}

// recalculateCardEntryForExtra recalculates cardID's own stored bill total
// for both the calendar period a card-tagged non-repayment recurring item's
// entry naturally lives in (year, month) and -- if different -- the payment
// period paymentPeriodFor would actually attribute it to given its due_day.
// GeneratePeriodEntries stores such an entry under the calendar month it
// naturally recurs in (so the Cashflow tab still shows it on its own due
// date), never translated through paymentPeriodFor -- so the period
// GetCardTaggedExtras actually folds it into (see there) can differ from
// the period it's stored under, and both need their stored totals kept in
// sync when this entry is created/changed/deleted.
func recalculateCardEntryForExtra(cardID int64, year, month int, dueDay *int) error {
	if err := recalculateCardEntry(cardID, year, month); err != nil {
		return err
	}
	if dueDay == nil {
		return nil
	}
	card, err := getCreditCard(cardID)
	if err != nil {
		return err
	}
	day := *dueDay
	if last := daysInMonth(year, month); day > last {
		day = last
	}
	date := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
	py, pm := paymentPeriodFor(card, date)
	if py == year && pm == month {
		return nil
	}
	return recalculateCardEntry(cardID, py, pm)
}

// sumPurchasesForPeriod totals this card's purchases whose payment period is
// (year, month). If a card checkpoint's own date falls in that same payment
// period (i.e. verifying/correcting the log partway through this statement
// cycle), the latest such checkpoint's balance is used as the starting
// point instead of the raw purchase log, and only purchases dated after it
// are added on top -- otherwise purchases missed by logging (e.g. a Google
// Pay tap that never got confirmed) would drift the repayment amount away
// from the real balance forever, since the checkpoint was never consulted.
func sumPurchasesForPeriod(cardID int64, year, month int) (total float64, hasData bool, oneOffTotal float64, err error) {
	card, err := getCreditCard(cardID)
	if err != nil {
		return 0, false, 0, err
	}

	// carries_balance cards (a fixed installment against a revolving balance,
	// e.g. a promotional-rate paydown) never derive their period payment from
	// checkpoints/purchases -- total/hasData stay zero/false so
	// recalculateCardEntry's default_amount fallback always fires, same as
	// "nothing logged yet" does for a pay-in-full card. Checkpoints/purchases
	// still feed CurrentCardBalance separately, just not this total.
	var hasCheckpoint bool
	var afterDate time.Time
	if !card.CarriesBalance {
		var checkpoint CardCheckpoint
		checkpoint, hasCheckpoint, err = latestCardCheckpointForPeriod(card, year, month)
		if err != nil {
			return 0, false, 0, err
		}
		if hasCheckpoint {
			total = checkpoint.Balance
			hasData = true
			afterDate = time.Date(checkpoint.PeriodYear, time.Month(checkpoint.PeriodMonth), checkpoint.PeriodDay, 0, 0, 0, 0, time.UTC)

			// A checkpoint is a snapshot of everything posted to the card up to that
			// date, including any earlier statement's bill that hasn't been paid off
			// yet -- that amount is already baked into checkpoint.Balance, but it's
			// also counted on its own as that earlier period's entry, so leaving it
			// in here would double it. Net it back out.
			prior, unpaidPrior, err := sumUnpaidPriorCardBills(cardID, year, month, afterDate)
			if err != nil {
				return 0, false, 0, err
			}
			total -= unpaidPrior
			if prior != nil {
				refunds, err := priorBillRefundsAfter(card, prior.PeriodYear, prior.PeriodMonth, afterDate)
				if err != nil {
					return 0, false, 0, err
				}
				total += refunds
			}
		}

		rows, err := database.Query(`
			SELECT amount, purchase_date, recurring_purchase_id FROM card_purchases WHERE credit_card_id = $1`, cardID)
		if err != nil {
			return 0, false, 0, err
		}
		defer rows.Close()

		for rows.Next() {
			var amount float64
			var purchaseDate time.Time
			var recurringPurchaseID *int64
			if err := rows.Scan(&amount, &purchaseDate, &recurringPurchaseID); err != nil {
				return 0, false, 0, err
			}
			py, pm, err := purchasePaymentPeriod(card, purchaseDate, amount)
			if err != nil {
				return 0, false, 0, err
			}
			if py != year || pm != month {
				continue
			}
			if hasCheckpoint && !purchaseDate.After(afterDate) {
				continue // already reflected in the checkpoint balance
			}
			if hasCheckpoint || recurringPurchaseID == nil {
				// A checkpoint anchors the whole period regardless of origin, and an
				// organic purchase (manually logged, Google Pay, PayPal) can only ever
				// be dated today or earlier -- either way, this is genuine evidence
				// the period is actively tracked, so it's fine to suppress the
				// default_amount fallback.
				total += amount
				hasData = true
			} else {
				// A recurring card subscription (e.g. a small monthly charge) gets its
				// card_purchases rows pre-generated for future periods nobody has
				// started tracking yet -- on its own that shouldn't count as "this
				// period has real data" (it would wrongly suppress a much larger
				// default_amount estimate down to just this subscription's amount),
				// but it must still be added on top once the fallback decision is made.
				oneOffTotal += amount
			}
		}
	}

	// Anything else tagged with this card -- true one-offs (e.g. a decaying
	// "sundries" contingency for anticipated-but-not-yet-logged spending) as
	// well as any other recurring item merely labelled with this card rather
	// than being its own repayment template (see GetCardTaggedExtras) --
	// added on top for the payment period directly, no paymentPeriodFor
	// translation needed since these aren't dated purchases. periodNet/
	// periodNetFrom exclude these from the general cash forecast so they
	// aren't also counted as an independent line -- they're folded in here.
	// Kept out of hasData/total deliberately: a lone one-off with no real
	// checkpoint/purchase data for the period must still ADD ON TOP of the
	// recurring item's flat default_amount fallback in recalculateCardEntry,
	// never silently replace it.
	extras, err := GetCardTaggedExtras(cardID, year, month)
	if err != nil {
		return 0, false, 0, err
	}
	for _, e := range extras {
		if hasCheckpoint && extraCoveredByCheckpoint(e, afterDate) {
			continue // already reflected in the checkpoint balance
		}
		if e.ItemType == "income" {
			oneOffTotal -= e.EffectiveAmount
		} else {
			oneOffTotal += e.EffectiveAmount
		}
	}
	return total, hasData, oneOffTotal, nil
}

// sumUnpaidPriorCardBills finds this card's own repayment entry for the
// payment period strictly before (year, month), and returns it (plus its
// effective amount) if it's still due to be netted out of checkpointDate's
// balance -- amounts a checkpoint dated after that period's bill was paid
// would already exclude from its running balance, but a checkpoint dated
// before the payment still has the old bill baked in regardless of the
// entry's current status, since marking an entry incurred doesn't
// retroactively change an already-recorded checkpoint. Returns nil if the
// card has no dedicated repayment recurring item (e.g. Barclaycard, paid
// down by a fixed amount rather than in full each cycle -- see
// recurringItemForCard), or if the prior bill is already reflected in
// checkpointDate's balance.
func sumUnpaidPriorCardBills(cardID int64, year, month int, checkpointDate time.Time) (*Entry, float64, error) {
	item, found, err := recurringItemForCard(cardID)
	if err != nil || !found {
		return nil, 0, err
	}
	// Only the single period immediately before this one -- a pay-in-full card
	// realistically has at most one statement awaiting payment at a time. An
	// older "planned" entry is almost always just never having been marked
	// paid rather than a genuine pile of unpaid statements, so scanning
	// further back would wrongly net out settled bills too.
	prevYear, prevMonth := prevPeriod(year, month)
	var e Entry
	err = database.QueryRow(`
		SELECT id, recurring_item_id, category_id, period_year, period_month, name, item_type,
		       planned_amount, actual_amount, status, credit_card_id, due_day, decay_per_week,
		       decay_start_date, decay_end_date, decay_per_day, incurred_date
		FROM entries WHERE recurring_item_id = $1 AND period_year = $2 AND period_month = $3`,
		item.id, prevYear, prevMonth,
	).Scan(&e.ID, &e.RecurringItemID, &e.CategoryID, &e.PeriodYear, &e.PeriodMonth, &e.Name, &e.ItemType,
		&e.PlannedAmount, &e.ActualAmount, &e.Status, &e.CreditCardID, &e.DueDay, &e.DecayPerWeek,
		&e.DecayStartDate, &e.DecayEndDate, &e.DecayPerDay, &e.IncurredDate)
	if err == sql.ErrNoRows {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	if e.Status == "incurred" && e.IncurredDate != nil && !e.IncurredDate.After(checkpointDate) {
		return nil, 0, nil
	}
	e.EffectiveAmount = effectiveEntryAmount(e.PlannedAmount, e.ActualAmount, e.DecayPerWeek, e.DecayStartDate, e.DecayEndDate, e.DecayPerDay)
	return &e, e.EffectiveAmount, nil
}

// prevPeriod steps a (year, month) pair back by one calendar month.
func prevPeriod(year, month int) (int, int) {
	month--
	if month < 1 {
		month = 12
		year--
	}
	return year, month
}

// windowEndForPeriod returns the statement-close date that determines
// payment period (year, month) -- the latest date D for which
// checkpointPaymentPeriod(card, D) == (year, month); charges on D itself
// already roll to the next statement (see paymentPeriodFor). Used to pro-rate a card's
// auto-sundries buffer against how much of that window a checkpoint has
// already covered (see proRatedSundries).
func windowEndForPeriod(card CreditCard, year, month int) time.Time {
	y, m := year, month
	for i := 0; i < card.PaymentDueMonthOffset; i++ {
		y, m = prevPeriod(y, m)
	}
	return time.Date(y, time.Month(m), card.StatementDay, 0, 0, 0, 0, time.UTC)
}

// windowStartForPeriod returns the statement-close date that opens payment
// period (year, month)'s window -- i.e. windowEndForPeriod of the previous
// payment period. Used as the no-checkpoint decay start for a fresh
// auto-sundries buffer: GeneratePeriodEntries can materialize a period's
// buffer well before that period's own window has even opened (Forecast/Grid
// sweep many consecutive months ahead), so anchoring decay to "today" would
// make a future period's buffer start decaying before any of its window has
// elapsed. effectiveEntryAmount already floors weeksElapsed at zero for a
// decay_start_date still in the future, so a not-yet-open window simply
// shows the full undecayed amount until it actually opens.
func windowStartForPeriod(card CreditCard, year, month int) time.Time {
	py, pm := prevPeriod(year, month)
	return windowEndForPeriod(card, py, pm)
}

// proRatedSundries sizes a card's auto-sundries buffer down to just the
// remainder of its payment period's window still uncovered by a checkpoint --
// a checkpoint only vouches for spending up to its own date, so only the
// days between it and the window's close (the next statement cut) are still
// "unlogged" and worth estimating. ok is false when the checkpoint is at or
// after the window's close, meaning nothing's left to buffer at all (e.g. a
// checkpoint dated exactly on the statement day).
func proRatedSundries(card CreditCard, year, month int, decayPerWeek *float64, checkpointDate time.Time) (amount float64, decayStart time.Time, ok bool) {
	windowEnd := windowEndForPeriod(card, year, month)
	remainingDays := windowEnd.Sub(checkpointDate).Hours() / 24
	if remainingDays <= 0 {
		return 0, time.Time{}, false
	}
	weekly := 0.0
	if decayPerWeek != nil {
		weekly = *decayPerWeek
	}
	return weekly * (remainingDays / 7), checkpointDate, true
}

// latestCardCheckpointForPeriod finds the most recent checkpoint for this
// card whose own date maps (via checkpointPaymentPeriod) to this same payment period -- i.e. it was taken partway
// through the statement cycle that pays out in (year, month).
func latestCardCheckpointForPeriod(card CreditCard, year, month int) (cp CardCheckpoint, found bool, err error) {
	rows, err := database.Query(`
		SELECT id, credit_card_id, period_year, period_month, period_day, balance
		FROM card_checkpoints WHERE credit_card_id = $1`, card.ID)
	if err != nil {
		return CardCheckpoint{}, false, err
	}
	defer rows.Close()

	var bestDate time.Time
	for rows.Next() {
		var c CardCheckpoint
		if err := rows.Scan(&c.ID, &c.CreditCardID, &c.PeriodYear, &c.PeriodMonth, &c.PeriodDay, &c.Balance); err != nil {
			return CardCheckpoint{}, false, err
		}
		cpDate := time.Date(c.PeriodYear, time.Month(c.PeriodMonth), c.PeriodDay, 0, 0, 0, 0, time.UTC)
		py, pm := checkpointPaymentPeriod(card, cpDate)
		if py != year || pm != month {
			continue
		}
		if !found || cpDate.After(bestDate) {
			cp, found, bestDate = c, true, cpDate
		}
	}
	return cp, found, nil
}

// CardPaymentBreakdown explains how a card's payment-period entry total was
// arrived at: the checkpoint it anchored to (if any), every purchase already
// folded into that checkpoint (informational -- doesn't add to Total), and
// every purchase added on top (does add to Total), in the same order
// sumPurchasesForPeriod would sum them.
type CardPaymentBreakdown struct {
	Checkpoint          *CardCheckpoint `json:"checkpoint"`
	CoveredByCheckpoint []CardPurchase  `json:"covered_by_checkpoint"`
	Purchases           []CardPurchase  `json:"purchases"`
	OneOffs             []Entry         `json:"one_offs"`            // card-tagged one-offs added on top (e.g. a sundries buffer)
	CoveredExtras       []Entry         `json:"covered_extras"`      // card-tagged recurring items already in the checkpoint (informational -- see extraCoveredByCheckpoint)
	UnpaidPriorBill     *Entry          `json:"unpaid_prior_bill"`   // netted out -- see sumUnpaidPriorCardBills
	DefaultAmountUsed   *float64        `json:"default_amount_used"` // set when no checkpoint/purchase exists yet and the recurring item's flat default was used instead -- see recalculateCardEntry
	EntryID             *int64          `json:"entry_id"`            // the card's own generated entry for this period, for editing it directly
	ManuallySet         bool            `json:"manually_set"`        // true if EntryID's amount is a what-if override -- see recalculateCardEntry
	Total               float64         `json:"total"`
}

// GetCardPaymentBreakdown mirrors sumPurchasesForPeriod exactly, but returns
// the checkpoint/purchases/one-offs/netted-prior-bill behind the total
// instead of just the sum.
func GetCardPaymentBreakdown(cardID int64, year, month int) (CardPaymentBreakdown, error) {
	card, err := getCreditCard(cardID)
	if err != nil {
		return CardPaymentBreakdown{}, err
	}

	result := CardPaymentBreakdown{}
	if item, found, ferr := recurringItemForCard(cardID); ferr == nil && found {
		var entryID int64
		var plannedAmount float64
		var manuallySet bool
		err := database.QueryRow(`
			SELECT id, planned_amount, manually_set FROM entries
			WHERE recurring_item_id=$1 AND period_year=$2 AND period_month=$3`,
			item.id, year, month,
		).Scan(&entryID, &plannedAmount, &manuallySet)
		if err == nil {
			result.EntryID = &entryID
			result.ManuallySet = manuallySet
			if manuallySet {
				// Mirrors recalculateCardEntry: a what-if override sticks until a
				// real checkpoint supersedes it, so skip the checkpoint/purchase
				// narrative entirely and just report the override itself. A
				// carries_balance card's checkpoints never supersede an override
				// at all (see recalculateCardEntry), so always short-circuit here.
				if card.CarriesBalance {
					result.Total = plannedAmount
					return result, nil
				}
				_, hasCheckpoint, cerr := latestCardCheckpointForPeriod(card, year, month)
				if cerr == nil && !hasCheckpoint {
					result.Total = plannedAmount
					return result, nil
				}
			}
		}
	}

	var hasCheckpoint bool
	var afterDate time.Time
	if card.CarriesBalance {
		// Checkpoints/purchases never drive this card's payment amount (see
		// sumPurchasesForPeriod) -- the breakdown mirrors that honestly by
		// leaving checkpoint/purchases empty and showing just the fixed
		// default_amount, same as "nothing logged yet" would for a
		// pay-in-full card.
		if item, found, ferr := recurringItemForCard(cardID); ferr == nil && found {
			amt := item.defaultAmount
			result.DefaultAmountUsed = &amt
			result.Total = amt
		}
	} else {
		var checkpoint CardCheckpoint
		checkpoint, hasCheckpoint, err = latestCardCheckpointForPeriod(card, year, month)
		if err != nil {
			return CardPaymentBreakdown{}, err
		}
		if hasCheckpoint {
			cp := checkpoint
			result.Checkpoint = &cp
			result.Total = checkpoint.Balance
			afterDate = time.Date(checkpoint.PeriodYear, time.Month(checkpoint.PeriodMonth), checkpoint.PeriodDay, 0, 0, 0, 0, time.UTC)

			entry, unpaidAmount, err := sumUnpaidPriorCardBills(cardID, year, month, afterDate)
			if err != nil {
				return CardPaymentBreakdown{}, err
			}
			if entry != nil {
				result.UnpaidPriorBill = entry
				result.Total -= unpaidAmount
				refunds, err := priorBillRefundsAfter(card, entry.PeriodYear, entry.PeriodMonth, afterDate)
				if err != nil {
					return CardPaymentBreakdown{}, err
				}
				result.Total += refunds
			}
		}

		rows, err := database.Query(`
			SELECT id, credit_card_id, description, amount, purchase_date, recurring_purchase_id, category_id
			FROM card_purchases WHERE credit_card_id = $1 ORDER BY purchase_date, id`, cardID)
		if err != nil {
			return CardPaymentBreakdown{}, err
		}
		defer rows.Close()

		hasRealPurchase := false
		var subscriptionOnlyTotal float64
		for rows.Next() {
			var p CardPurchase
			if err := rows.Scan(&p.ID, &p.CreditCardID, &p.Description, &p.Amount, &p.PurchaseDate, &p.RecurringPurchaseID, &p.CategoryID); err != nil {
				return CardPaymentBreakdown{}, err
			}
			py, pm, err := purchasePaymentPeriod(card, p.PurchaseDate, p.Amount)
			if err != nil {
				return CardPaymentBreakdown{}, err
			}
			if py != year || pm != month {
				continue
			}
			if hasCheckpoint && !p.PurchaseDate.After(afterDate) {
				result.CoveredByCheckpoint = append(result.CoveredByCheckpoint, p)
				continue
			}
			result.Purchases = append(result.Purchases, p)
			// A recurring subscription's purchase can be pre-generated for a future
			// period nobody has started tracking yet -- see sumPurchasesForPeriod --
			// so on its own (no checkpoint) it shouldn't count as "real" for the
			// purpose of deciding whether to also apply the default_amount fallback;
			// its amount is held back and added on top below instead, alongside the
			// fallback decision, rather than into result.Total directly here.
			if hasCheckpoint || p.RecurringPurchaseID == nil {
				result.Total += p.Amount
				hasRealPurchase = true
			} else {
				subscriptionOnlyTotal += p.Amount
			}
		}

		// Mirrors recalculateCardEntry: with no checkpoint and nothing real logged
		// yet for this period, the entry's own total falls back to the recurring
		// item's flat default_amount -- shown here too so the breakdown matches
		// what the entry actually displays, with one-offs still added on top below.
		if !hasCheckpoint && !hasRealPurchase {
			if item, found, ferr := recurringItemForCard(cardID); ferr == nil && found {
				amt := item.defaultAmount
				result.DefaultAmountUsed = &amt
				result.Total = amt
			}
		}
		result.Total += subscriptionOnlyTotal
	}

	oneOffs, err := GetCardTaggedExtras(cardID, year, month)
	if err != nil {
		return CardPaymentBreakdown{}, err
	}
	for _, e := range oneOffs {
		if hasCheckpoint && extraCoveredByCheckpoint(e, afterDate) {
			result.CoveredExtras = append(result.CoveredExtras, e)
			continue
		}
		result.OneOffs = append(result.OneOffs, e)
		if e.ItemType == "income" {
			result.Total -= e.EffectiveAmount
		} else {
			result.Total += e.EffectiveAmount
		}
	}
	return result, nil
}

func GetCardPurchasesByMonth(year, month int) ([]CardPurchase, error) {
	rows, err := database.Query(`
		SELECT id, credit_card_id, description, amount, purchase_date, recurring_purchase_id, category_id
		FROM card_purchases
		WHERE EXTRACT(YEAR FROM purchase_date) = $1 AND EXTRACT(MONTH FROM purchase_date) = $2
		ORDER BY purchase_date, id`, year, month)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CardPurchase
	for rows.Next() {
		var p CardPurchase
		if err := rows.Scan(&p.ID, &p.CreditCardID, &p.Description, &p.Amount, &p.PurchaseDate, &p.RecurringPurchaseID, &p.CategoryID); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

func GetCardPurchases(cardID int64) ([]CardPurchase, error) {
	rows, err := database.Query(`
		SELECT id, credit_card_id, description, amount, purchase_date, recurring_purchase_id, category_id
		FROM card_purchases WHERE credit_card_id = $1 ORDER BY purchase_date DESC, id DESC`, cardID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CardPurchase
	for rows.Next() {
		var p CardPurchase
		if err := rows.Scan(&p.ID, &p.CreditCardID, &p.Description, &p.Amount, &p.PurchaseDate, &p.RecurringPurchaseID, &p.CategoryID); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

func AddCardPurchase(p CardPurchase) (int64, error) {
	var id int64
	err := database.QueryRow(`
		INSERT INTO card_purchases (credit_card_id, description, amount, purchase_date, recurring_purchase_id, category_id)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING id`,
		p.CreditCardID, p.Description, p.Amount, p.PurchaseDate, p.RecurringPurchaseID, p.CategoryID,
	).Scan(&id)
	if err != nil {
		return 0, err
	}

	card, err := getCreditCard(p.CreditCardID)
	if err != nil {
		return id, err
	}
	if err := recalculatePurchasePeriod(card, p.PurchaseDate, p.Amount); err != nil {
		return id, err
	}
	return id, refreshPresentsIfCategory(p.CategoryID)
}

// UpdateCardPurchase edits a (manually-added) purchase's description/amount/
// date, recalculating both its old and new payment period -- editing the
// date can move it from one card payment entry to another.
func UpdateCardPurchase(id int64, p CardPurchase) error {
	var oldCardID int64
	var oldDate time.Time
	var oldAmount float64
	var oldCategoryID *int64
	err := database.QueryRow(`SELECT credit_card_id, purchase_date, amount, category_id FROM card_purchases WHERE id=$1`, id).
		Scan(&oldCardID, &oldDate, &oldAmount, &oldCategoryID)
	if err != nil {
		return err
	}

	if _, err := database.Exec(`
		UPDATE card_purchases SET description=$2, amount=$3, purchase_date=$4, category_id=$5 WHERE id=$1`,
		id, p.Description, p.Amount, p.PurchaseDate, p.CategoryID,
	); err != nil {
		return err
	}

	oldCard, err := getCreditCard(oldCardID)
	if err != nil {
		return err
	}
	if err := recalculatePurchasePeriod(oldCard, oldDate, oldAmount); err != nil {
		return err
	}
	if err := recalculatePurchasePeriod(oldCard, p.PurchaseDate, p.Amount); err != nil {
		return err
	}
	return refreshPresentsIfCategory(oldCategoryID, p.CategoryID)
}

func DeleteCardPurchase(id int64) error {
	var cardID int64
	var purchaseDate time.Time
	var amount float64
	var categoryID *int64
	err := database.QueryRow(`SELECT credit_card_id, purchase_date, amount, category_id FROM card_purchases WHERE id=$1`, id).
		Scan(&cardID, &purchaseDate, &amount, &categoryID)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}

	if _, err := database.Exec(`DELETE FROM card_purchases WHERE id=$1`, id); err != nil {
		return err
	}

	card, err := getCreditCard(cardID)
	if err != nil {
		return err
	}
	if err := recalculatePurchasePeriod(card, purchaseDate, amount); err != nil {
		return err
	}
	return refreshPresentsIfCategory(categoryID)
}

// ---- Recurring items (templates) ----

func GetRecurringItems() ([]RecurringItem, error) {
	rows, err := database.Query(`
		SELECT id, category_id, name, item_type, frequency, default_amount,
		       due_day, target_month, anchor_date::text, credit_card_id, active, notes,
		       sundries_amount, sundries_decay_per_week
		FROM recurring_items ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RecurringItem
	for rows.Next() {
		var r RecurringItem
		if err := rows.Scan(&r.ID, &r.CategoryID, &r.Name, &r.ItemType, &r.Frequency,
			&r.DefaultAmount, &r.DueDay, &r.TargetMonth, &r.AnchorDate, &r.CreditCardID, &r.Active, &r.Notes,
			&r.SundriesAmount, &r.SundriesDecayPerWeek); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

func AddRecurringItem(r RecurringItem) (int64, error) {
	var id int64
	err := database.QueryRow(`
		INSERT INTO recurring_items
			(category_id, name, item_type, frequency, default_amount, due_day, target_month, anchor_date, credit_card_id, active, notes, sundries_amount, sundries_decay_per_week)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13) RETURNING id`,
		r.CategoryID, r.Name, r.ItemType, r.Frequency, r.DefaultAmount,
		r.DueDay, r.TargetMonth, r.AnchorDate, r.CreditCardID, r.Active, r.Notes,
		r.SundriesAmount, r.SundriesDecayPerWeek,
	).Scan(&id)
	return id, err
}

func UpdateRecurringItem(id int64, r RecurringItem) error {
	// Read old default_amount/credit_card_id so we can propagate a change to
	// entries that still carry them (i.e. the entry has never had real
	// purchases logged and is just showing the template estimate), and know
	// whether a card tag was added, removed, or changed.
	var oldAmount sql.NullFloat64
	var oldCreditCardID *int64
	_ = database.QueryRow(`SELECT default_amount, credit_card_id FROM recurring_items WHERE id=$1`, id).Scan(&oldAmount, &oldCreditCardID)

	_, err := database.Exec(`
		UPDATE recurring_items SET
			category_id=$2, name=$3, item_type=$4, frequency=$5, default_amount=$6,
			due_day=$7, target_month=$8, anchor_date=$9, credit_card_id=$10, active=$11, notes=$12,
			sundries_amount=$13, sundries_decay_per_week=$14
		WHERE id=$1`,
		id, r.CategoryID, r.Name, r.ItemType, r.Frequency, r.DefaultAmount,
		r.DueDay, r.TargetMonth, r.AnchorDate, r.CreditCardID, r.Active, r.Notes,
		r.SundriesAmount, r.SundriesDecayPerWeek,
	)
	if err != nil {
		return err
	}

	// An inactive template stops generating entries, but ones generated ahead
	// of time while it was active would otherwise linger and keep counting in
	// the forecast (e.g. a pension replaced by a split pair, double-counted
	// for months). Drop its unpaid entries from the current period on; past
	// periods and anything paid stay as history. DeleteEntry keeps any card
	// bill totals in step.
	if !r.Active {
		now := time.Now()
		rows, err := database.Query(`
			SELECT id FROM entries
			WHERE recurring_item_id = $1 AND status = 'planned' AND actual_amount IS NULL
			  AND (period_year, period_month) >= ($2, $3)`,
			id, now.Year(), int(now.Month()))
		if err != nil {
			return err
		}
		var stale []int64
		for rows.Next() {
			var entryID int64
			if rows.Scan(&entryID) == nil {
				stale = append(stale, entryID)
			}
		}
		rows.Close()
		for _, entryID := range stale {
			if err := DeleteEntry(entryID); err != nil {
				return err
			}
		}
	}

	// Propagate due_day change to unpaid entries so their position matches the template.
	// A four_weekly or weekly item's day drifts month to month, so its template
	// due_day is meaningless for any particular entry -- realign from the anchor instead.
	if (r.Frequency == "four_weekly" || r.Frequency == "weekly") && r.AnchorDate != nil {
		if err := realignFourWeeklyEntries(id); err != nil {
			return err
		}
	} else if r.DueDay != nil {
		database.Exec(`UPDATE entries SET due_day = $1 WHERE recurring_item_id = $2 AND actual_amount IS NULL`,
			*r.DueDay, id)
	}
	// Propagate item_type change to unpaid entries so their income/expense sign
	// matches the template -- otherwise an already-generated entry keeps whatever
	// type it had at generation time forever, silently throwing off carried-forward.
	database.Exec(`UPDATE entries SET item_type = $1 WHERE recurring_item_id = $2 AND actual_amount IS NULL`,
		r.ItemType, id)
	// When frequency is changed to last_working_day, recalculate each unpaid entry's
	// due_day to the correct last Mon-Fri for its own period.
	if r.Frequency == "last_working_day" {
		rows, err := database.Query(`
			SELECT DISTINCT period_year, period_month FROM entries
			WHERE recurring_item_id = $1 AND actual_amount IS NULL`, id)
		if err == nil {
			type period struct{ year, month int }
			var periods []period
			for rows.Next() {
				var p period
				if rows.Scan(&p.year, &p.month) == nil {
					periods = append(periods, p)
				}
			}
			rows.Close()
			for _, p := range periods {
				day := lastWorkingDayOfMonth(p.year, p.month)
				database.Exec(`UPDATE entries SET due_day = $1 WHERE recurring_item_id = $2 AND period_year = $3 AND period_month = $4 AND actual_amount IS NULL`,
					day, id, p.year, p.month)
			}
		}
	}

	// isCardRepaymentItem reports whether this template IS cardID's own
	// designated repayment item (recurringItemForCard) -- as opposed to a
	// recurring item merely labelled with a card, e.g. "Dog pills" tagged to
	// Jenny's card. Only the former's own entries get recalculated via
	// recalculateCardEntry (checkpoint/purchase-derived); the latter's own
	// entries just carry their own default_amount directly.
	isCardRepaymentItem := func(cardID int64) bool {
		item, found, ferr := recurringItemForCard(cardID)
		return ferr == nil && found && item.id == id
	}

	amountChanged := r.DefaultAmount != nil && oldAmount.Valid && *r.DefaultAmount != oldAmount.Float64
	if amountChanged && (r.CreditCardID == nil || !isCardRepaymentItem(*r.CreditCardID)) {
		// Not a card's own repayment item (including a plain non-card item) --
		// its own entries just carry the template's own amount, no
		// checkpoint/purchase math involved, so update them directly. This
		// used to only happen for non-card items, leaving a card-tagged
		// non-repayment item's own entries stuck at the old amount forever.
		database.Exec(`
			UPDATE entries SET planned_amount = $1
			WHERE recurring_item_id = $2 AND actual_amount IS NULL`,
			*r.DefaultAmount, id)
	}

	// Whenever this item is (or was) tagged with a card it doesn't itself
	// represent the repayment for, that card's own stored bill total needs
	// refreshing -- not just on an amount change, but due_day, active, or the
	// card tag itself being added/removed/changed, any of which can add,
	// remove, or move its contribution to that card's bill (see
	// GetCardTaggedExtras). A card's own repayment item doesn't need this --
	// its own entries are recalculated via recalculateCardEntry above/below
	// (amount change) or already reflect due_day/item_type changes directly.
	recalcCardIfNotRepayment := func(cardID *int64) error {
		if cardID == nil || isCardRepaymentItem(*cardID) {
			return nil
		}
		rows, err := database.Query(`
			SELECT period_year, period_month, due_day FROM entries
			WHERE recurring_item_id = $1 AND actual_amount IS NULL`, id)
		if err != nil {
			return err
		}
		type period struct {
			year, month int
			dueDay      *int
		}
		var periods []period
		for rows.Next() {
			var p period
			if rows.Scan(&p.year, &p.month, &p.dueDay) == nil {
				periods = append(periods, p)
			}
		}
		rows.Close()
		for _, p := range periods {
			if err := recalculateCardEntryForExtra(*cardID, p.year, p.month, p.dueDay); err != nil {
				return err
			}
		}
		return nil
	}
	if err := recalcCardIfNotRepayment(oldCreditCardID); err != nil {
		return err
	}
	if (oldCreditCardID == nil) != (r.CreditCardID == nil) ||
		(oldCreditCardID != nil && r.CreditCardID != nil && *oldCreditCardID != *r.CreditCardID) {
		if err := recalcCardIfNotRepayment(r.CreditCardID); err != nil {
			return err
		}
	}

	// A card's own repayment item's amount change still needs the full
	// checkpoint/purchase-aware recalculation, not a direct overwrite.
	if amountChanged && r.CreditCardID != nil && isCardRepaymentItem(*r.CreditCardID) {
		rows, err := database.Query(`
			SELECT DISTINCT period_year, period_month FROM entries
			WHERE recurring_item_id = $1 AND actual_amount IS NULL`, id)
		if err == nil {
			type period struct{ year, month int }
			var periods []period
			for rows.Next() {
				var p period
				if rows.Scan(&p.year, &p.month) == nil {
					periods = append(periods, p)
				}
			}
			rows.Close()
			for _, p := range periods {
				recalculateCardEntry(*r.CreditCardID, p.year, p.month)
			}
		}
	}
	return nil
}

func DeleteRecurringItem(id int64) error {
	// Any planned entry tagged to a card gets folded into that card's bill
	// total -- capture which (card, period) pairs are about to lose an entry
	// so their stored totals can be refreshed after the delete.
	rows, err := database.Query(`
		SELECT credit_card_id, period_year, period_month, due_day
		FROM entries WHERE recurring_item_id=$1 AND status='planned' AND credit_card_id IS NOT NULL`, id)
	if err != nil {
		return err
	}
	type cardPeriod struct {
		cardID      int64
		year, month int
		dueDay      *int
	}
	var affected []cardPeriod
	for rows.Next() {
		var cp cardPeriod
		if err := rows.Scan(&cp.cardID, &cp.year, &cp.month, &cp.dueDay); err != nil {
			rows.Close()
			return err
		}
		affected = append(affected, cp)
	}
	rows.Close()

	// Remove planned entries generated from this item; null out the FK on
	// incurred ones so the historical record is kept but the item can be deleted.
	if _, err := database.Exec(`DELETE FROM entries WHERE recurring_item_id=$1 AND status='planned'`, id); err != nil {
		return err
	}
	if _, err := database.Exec(`UPDATE entries SET recurring_item_id=NULL WHERE recurring_item_id=$1`, id); err != nil {
		return err
	}
	if _, err := database.Exec(`DELETE FROM recurring_items WHERE id=$1`, id); err != nil {
		return err
	}

	for _, cp := range affected {
		if err := recalculateCardEntryForExtra(cp.cardID, cp.year, cp.month, cp.dueDay); err != nil {
			return err
		}
	}
	return nil
}

// ---- Entries ----

func GetEntries(year, month int) ([]Entry, error) {
	rows, err := database.Query(`
		SELECT id, recurring_item_id, category_id, period_year, period_month,
		       name, item_type, planned_amount, actual_amount, status, credit_card_id, due_day,
		       decay_per_week, decay_start_date, decay_end_date, auto_sundries, incurred_date, savings_account_id,
		       decay_per_day, holiday_id
		FROM entries WHERE period_year=$1 AND period_month=$2 ORDER BY due_day NULLS LAST, id`, year, month)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var e Entry
		if err := rows.Scan(&e.ID, &e.RecurringItemID, &e.CategoryID, &e.PeriodYear, &e.PeriodMonth,
			&e.Name, &e.ItemType, &e.PlannedAmount, &e.ActualAmount, &e.Status, &e.CreditCardID, &e.DueDay,
			&e.DecayPerWeek, &e.DecayStartDate, &e.DecayEndDate, &e.AutoSundries, &e.IncurredDate, &e.SavingsAccountID,
			&e.DecayPerDay, &e.HolidayID); err != nil {
			return nil, err
		}
		e.EffectiveAmount = effectiveEntryAmount(e.PlannedAmount, e.ActualAmount, e.DecayPerWeek, e.DecayStartDate, e.DecayEndDate, e.DecayPerDay)
		out = append(out, e)
	}
	return out, nil
}

func addEntry(e Entry) (int64, error) {
	if e.DecayPerWeek != nil && e.DecayStartDate == nil {
		today := time.Now().Truncate(24 * time.Hour)
		e.DecayStartDate = &today
	}
	// An entry can be created already incurred (e.g. ConfirmBankPaymentActivity's
	// one-off add for a bank notification that's already happened) -- default its
	// incurred_date to today unless the client supplied the real date.
	if e.Status == "incurred" && e.IncurredDate == nil {
		today := time.Now().Truncate(24 * time.Hour)
		e.IncurredDate = &today
	}
	var id int64
	err := database.QueryRow(`
		INSERT INTO entries
			(recurring_item_id, category_id, period_year, period_month, name, item_type,
			 planned_amount, actual_amount, status, credit_card_id, due_day, decay_per_week, decay_start_date,
			 incurred_date, savings_account_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15) RETURNING id`,
		e.RecurringItemID, e.CategoryID, e.PeriodYear, e.PeriodMonth, e.Name, e.ItemType,
		e.PlannedAmount, e.ActualAmount, e.Status, e.CreditCardID, e.DueDay, e.DecayPerWeek, e.DecayStartDate,
		e.IncurredDate, e.SavingsAccountID,
	).Scan(&id)
	if err != nil {
		return id, err
	}
	if e.RecurringItemID == nil && e.CreditCardID != nil {
		if err := recalculateCardEntryForExtra(*e.CreditCardID, e.PeriodYear, e.PeriodMonth, e.DueDay); err != nil {
			return id, err
		}
	}
	return id, nil
}

func updateEntry(id int64, e Entry) error {
	// If decay is being turned on (or the client omitted the field while it's
	// already running) without a start date, don't silently disable decay --
	// fall back to whatever's already stored, or today if this is genuinely new.
	if e.DecayPerWeek != nil && e.DecayStartDate == nil {
		var existing *time.Time
		_ = database.QueryRow(`SELECT decay_start_date FROM entries WHERE id=$1`, id).Scan(&existing)
		if existing != nil {
			e.DecayStartDate = existing
		} else {
			today := time.Now().Truncate(24 * time.Hour)
			e.DecayStartDate = &today
		}
	}

	var oldRecurringItemID *int64
	var oldCreditCardID *int64
	var periodYear, periodMonth int
	var oldStatus string
	var oldDueDay *int
	_ = database.QueryRow(`SELECT recurring_item_id, credit_card_id, period_year, period_month, status, due_day FROM entries WHERE id=$1`, id).
		Scan(&oldRecurringItemID, &oldCreditCardID, &periodYear, &periodMonth, &oldStatus, &oldDueDay)

	// incurred_date records when this entry actually became incurred, so a
	// checkpoint taken between that real date and the entry's due_day doesn't
	// double-count it -- see periodNetFrom/periodMinBalance and
	// sumUnpaidPriorCardBills. The client may set it explicitly (e.g. the
	// Mark paid/received dialog's date picker, or a bank notification's own
	// date) to record a payment that happened early/late/backdated; if it
	// doesn't, fall back to preserving whatever's already stored on a no-op
	// re-save, or stamping today on a fresh planned -> incurred transition.
	// Cleared if reverted back to planned.
	var incurredDate *time.Time
	if e.Status == "incurred" {
		if e.IncurredDate != nil {
			incurredDate = e.IncurredDate
		} else if oldStatus == "incurred" {
			_ = database.QueryRow(`SELECT incurred_date FROM entries WHERE id=$1`, id).Scan(&incurredDate)
		} else {
			today := time.Now().Truncate(24 * time.Hour)
			incurredDate = &today
		}
	}

	_, err := database.Exec(`
		UPDATE entries SET
			category_id=$2, name=$3, item_type=$4, planned_amount=$5,
			actual_amount=$6, status=$7, credit_card_id=$8, due_day=$9,
			decay_per_week=$10, decay_start_date=$11, incurred_date=$12, savings_account_id=$13
		WHERE id=$1`,
		id, e.CategoryID, e.Name, e.ItemType, e.PlannedAmount, e.ActualAmount, e.Status, e.CreditCardID, e.DueDay,
		e.DecayPerWeek, e.DecayStartDate, incurredDate, e.SavingsAccountID,
	)
	if err != nil {
		return err
	}

	// Anything tagged with a card other than that card's own designated
	// repayment entry feeds into that card's bill (see GetCardTaggedExtras) --
	// a true one-off, or another recurring item merely labelled with a card
	// (e.g. a recurring purchase actually paid via it) rather than being the
	// repayment template itself. Recalculate whichever card(s) this edit
	// affects, old and new, in case the tag was added, removed, or changed.
	// The repayment entry itself doesn't need this -- recalculateCardEntry
	// keeps it in sync via its own upsert (see the block below instead).
	recalcIfNotRepayment := func(cardID *int64, recurringItemID *int64, dueDay *int) error {
		if cardID == nil {
			return nil
		}
		item, found, err := recurringItemForCard(*cardID)
		if err != nil {
			return err
		}
		if found && recurringItemID != nil && *recurringItemID == item.id {
			return nil
		}
		return recalculateCardEntryForExtra(*cardID, periodYear, periodMonth, dueDay)
	}
	if err := recalcIfNotRepayment(oldCreditCardID, oldRecurringItemID, oldDueDay); err != nil {
		return err
	}
	dueDayChanged := (oldDueDay == nil) != (e.DueDay == nil) ||
		(oldDueDay != nil && e.DueDay != nil && *oldDueDay != *e.DueDay)
	if dueDayChanged || (oldCreditCardID == nil) != (e.CreditCardID == nil) ||
		(oldCreditCardID != nil && e.CreditCardID != nil && *oldCreditCardID != *e.CreditCardID) {
		if err := recalcIfNotRepayment(e.CreditCardID, e.RecurringItemID, e.DueDay); err != nil {
			return err
		}
	}

	// If this entry IS a card's own repayment item, its paid/unpaid status
	// feeds sumUnpaidPriorCardBills for every later period of that same card
	// -- keep them all in sync whenever it changes (e.g. marking it paid).
	if oldRecurringItemID != nil {
		var cardID *int64
		_ = database.QueryRow(`SELECT credit_card_id FROM recurring_items WHERE id=$1`, *oldRecurringItemID).Scan(&cardID)
		if cardID != nil {
			// This endpoint is never called by the automatic recalculation path
			// (recalculateCardEntry writes planned_amount directly via SQL), so
			// reaching here means a user deliberately edited the card's own
			// payment total -- a what-if guess for this period. Mark it so
			// recalculateCardEntry leaves it alone until a real checkpoint
			// supersedes it.
			if _, err := database.Exec(`UPDATE entries SET manually_set = TRUE WHERE id=$1`, id); err != nil {
				return err
			}
			if err := recalculateLaterCardEntries(*cardID, periodYear, periodMonth); err != nil {
				return err
			}
		}
	}
	return nil
}

// recalculateLaterCardEntries recalculates every already-generated entry for
// this card's own repayment item in payment periods strictly after
// (year, month) -- used whenever an earlier period's paid/unpaid status
// changes, since sumUnpaidPriorCardBills for everything after it depends on it.
func recalculateLaterCardEntries(cardID int64, year, month int) error {
	item, found, err := recurringItemForCard(cardID)
	if err != nil || !found {
		return err
	}
	rows, err := database.Query(`
		SELECT DISTINCT period_year, period_month FROM entries
		WHERE recurring_item_id = $1
		AND (period_year > $2 OR (period_year = $2 AND period_month > $3))`,
		item.id, year, month)
	if err != nil {
		return err
	}
	type period struct{ year, month int }
	var periods []period
	for rows.Next() {
		var p period
		if err := rows.Scan(&p.year, &p.month); err != nil {
			rows.Close()
			return err
		}
		periods = append(periods, p)
	}
	rows.Close()
	for _, p := range periods {
		if err := recalculateCardEntry(cardID, p.year, p.month); err != nil {
			return err
		}
	}
	return nil
}

func deleteEntry(id int64) error {
	var recurringItemID *int64
	var creditCardID *int64
	var periodYear, periodMonth int
	var dueDay *int
	_ = database.QueryRow(`SELECT recurring_item_id, credit_card_id, period_year, period_month, due_day FROM entries WHERE id=$1`, id).
		Scan(&recurringItemID, &creditCardID, &periodYear, &periodMonth, &dueDay)

	_, err := database.Exec(`DELETE FROM entries WHERE id=$1`, id)
	if err != nil {
		return err
	}
	if recurringItemID == nil && creditCardID != nil {
		return recalculateCardEntryForExtra(*creditCardID, periodYear, periodMonth, dueDay)
	}
	if recurringItemID != nil {
		var cardID *int64
		_ = database.QueryRow(`SELECT credit_card_id FROM recurring_items WHERE id=$1`, *recurringItemID).Scan(&cardID)
		if cardID != nil {
			return recalculateLaterCardEntries(*cardID, periodYear, periodMonth)
		}
	}
	return nil
}

// GeneratePeriodEntries creates entries for (year, month) from active
// recurring_items templates, if they don't already exist. Safe to call
// repeatedly (idempotent via the entries.recurring_item_id/year/month
// unique constraint). Returns how many new entries were created.
//
//   - monthly items: generated every period.
//   - annual items: generated only when target_month matches, so they
//     reappear automatically the following year instead of being lost.
//   - irregular items: never auto-generated; added ad-hoc via AddEntry.
func GeneratePeriodEntries(year, month int) (int, error) {
	rows, err := database.Query(`
		SELECT id, category_id, name, item_type, frequency, default_amount, anchor_date, credit_card_id, due_day,
		       sundries_amount, sundries_decay_per_week
		FROM recurring_items
		WHERE active = TRUE
		  AND (
		    (frequency = 'monthly' AND (
		      anchor_date IS NULL
		      OR (EXTRACT(YEAR FROM anchor_date) * 12 + EXTRACT(MONTH FROM anchor_date)) <= ($2 * 12 + $1)
		    ))
		    OR (frequency = 'last_working_day' AND (
		      anchor_date IS NULL
		      OR (EXTRACT(YEAR FROM anchor_date) * 12 + EXTRACT(MONTH FROM anchor_date)) <= ($2 * 12 + $1)
		    ))
		    OR (frequency = 'annual' AND target_month = $1)
		    OR (frequency = 'four_weekly' AND anchor_date IS NOT NULL)
		    OR (frequency = 'weekly' AND anchor_date IS NOT NULL)
		    OR (frequency = 'three_monthly' AND anchor_date IS NOT NULL)
		  )`, month, year)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	type tmpl struct {
		id                   int64
		categoryID           int64
		name                 string
		itemType             string
		frequency            string
		defaultAmount        *float64
		anchorDate           *time.Time
		creditCardID         *int64
		dueDay               *int
		sundriesAmount       *float64
		sundriesDecayPerWeek *float64
	}
	var templates []tmpl
	for rows.Next() {
		var t tmpl
		if err := rows.Scan(&t.id, &t.categoryID, &t.name, &t.itemType, &t.frequency, &t.defaultAmount, &t.anchorDate, &t.creditCardID, &t.dueDay,
			&t.sundriesAmount, &t.sundriesDecayPerWeek); err != nil {
			return 0, err
		}
		templates = append(templates, t)
	}

	// insertGeneratedEntry inserts (idempotently, via occurrence_seq alongside
	// the usual recurring_item_id/period key) one occurrence of a template's
	// entry for (year, month) and backfills due_day on it if it already
	// existed without one. occurrence_seq is always 0 except for a
	// four_weekly or weekly item's second-or-later occurrence within the same month.
	insertGeneratedEntry := func(t tmpl, occurrenceSeq int, amount float64, dueDay *int) (created int, err error) {
		res, err := database.Exec(`
			INSERT INTO entries (recurring_item_id, category_id, period_year, period_month, name, item_type, planned_amount, credit_card_id, due_day, occurrence_seq)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
			ON CONFLICT (recurring_item_id, period_year, period_month, occurrence_seq) DO NOTHING`,
			t.id, t.categoryID, year, month, t.name, t.itemType, amount, t.creditCardID, dueDay, occurrenceSeq,
		)
		if err != nil {
			return 0, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			created = 1
		}
		if dueDay != nil {
			if _, err := database.Exec(`
				UPDATE entries SET due_day = $1
				WHERE recurring_item_id = $2 AND period_year = $3 AND period_month = $4 AND occurrence_seq = $5 AND due_day IS NULL`,
				*dueDay, t.id, year, month, occurrenceSeq,
			); err != nil {
				return created, err
			}
		}
		return created, nil
	}

	created := 0
	for _, t := range templates {
		amount := 0.0
		if t.defaultAmount != nil {
			amount = *t.defaultAmount
		}

		dueDay := t.dueDay
		if t.frequency == "last_working_day" {
			day := lastWorkingDayOfMonth(year, month)
			dueDay = &day
		}
		if t.frequency == "three_monthly" {
			if t.anchorDate == nil || !threeMonthlyFires(*t.anchorDate, year, month) {
				continue
			}
		}

		createdThisTemplate := 0
		if t.frequency == "four_weekly" || t.frequency == "weekly" {
			// A 28-day cycle can land twice in one calendar month, a 7-day
			// one four or five times -- each occurrence gets its own entry
			// (own day, own single-occurrence amount) instead of being merged
			// into one inflated, single-day row.
			days := cycleDaysInMonth(*t.anchorDate, cycleLengthDays(t.frequency), year, month)
			if len(days) == 0 {
				continue // this cycle's 28-day drift means not every month gets one
			}
			for seq, day := range days {
				d := day
				n, err := insertGeneratedEntry(t, seq, amount, &d)
				if err != nil {
					return created, err
				}
				created += n
				createdThisTemplate += n
			}
		} else {
			n, err := insertGeneratedEntry(t, 0, amount, dueDay)
			if err != nil {
				return created, err
			}
			created += n
			createdThisTemplate += n
		}

		isRepaymentItem := false
		if t.creditCardID != nil {
			if item, found, ferr := recurringItemForCard(*t.creditCardID); ferr == nil && found && item.id == t.id {
				isRepaymentItem = true
			}
		}

		// A newly-materialized entry tagged with a card, but not that card's
		// own designated repayment item (e.g. "Dog pills" tagged to Jenny's
		// card), needs that card's own stored bill total refreshed to pick it
		// up right away -- otherwise the live-computed total (see
		// GetCardTaggedExtras) and the card's own stored planned_amount
		// silently disagree until something else happens to trigger a
		// recalculation.
		if createdThisTemplate > 0 && t.creditCardID != nil && !isRepaymentItem {
			if err := recalculateCardEntryForExtra(*t.creditCardID, year, month, dueDay); err != nil {
				return created, err
			}
		}

		// A card-linked item with sundries_amount set auto-generates its own
		// decaying one-off buffer for this period too (see migration 016) --
		// the automatic version of the "add a decaying sundries entry" workflow
		// described in the user manual, for cards whose default_amount was
		// deliberately zeroed in favour of this buffer. auto_sundries's partial
		// unique index keeps this idempotent across repeat calls; ON CONFLICT DO
		// NOTHING means recalculateCardEntry only needs to run when a new buffer
		// was actually inserted, not one already sitting there decaying.
		//
		// If a checkpoint already anchors this exact period, the buffer is
		// pro-rated down to just the remainder of the window the checkpoint
		// hasn't vouched for yet (see proRatedSundries) rather than either
		// stacking the full amount on top of real data or being skipped
		// outright -- a checkpoint only confirms spending up to its own date,
		// so only the days after it until the next statement cut are still
		// "unlogged" and worth estimating. skipInsert stays true (no buffer at
		// all) only when the checkpoint is at or after the window's close.
		if t.creditCardID != nil && t.sundriesAmount != nil {
			card, cerr := getCreditCard(*t.creditCardID)
			if cerr != nil {
				return created, cerr
			}
			amount := *t.sundriesAmount
			decayStart := windowStartForPeriod(card, year, month)
			skipInsert := false

			checkpoint, hasCheckpoint, cerr := latestCardCheckpointForPeriod(card, year, month)
			if cerr != nil {
				return created, cerr
			}
			if hasCheckpoint {
				checkpointDate := time.Date(checkpoint.PeriodYear, time.Month(checkpoint.PeriodMonth), checkpoint.PeriodDay, 0, 0, 0, 0, time.UTC)
				proAmount, proStart, ok := proRatedSundries(card, year, month, t.sundriesDecayPerWeek, checkpointDate)
				if !ok {
					skipInsert = true
				} else {
					amount, decayStart = proAmount, proStart
				}
			}

			if !skipInsert {
				var newID int64
				err := database.QueryRow(`
					INSERT INTO entries (category_id, period_year, period_month, name, item_type, planned_amount, credit_card_id, decay_per_week, decay_start_date, decay_end_date, auto_sundries)
					VALUES ($1,$2,$3,$4,'expense',$5,$6,$7,$8,$9,TRUE)
					ON CONFLICT (credit_card_id, period_year, period_month) WHERE auto_sundries DO NOTHING
					RETURNING id`,
					t.categoryID, year, month, t.name+" sundries", amount, *t.creditCardID, t.sundriesDecayPerWeek, decayStart, windowEndForPeriod(card, year, month),
				).Scan(&newID)
				if err != nil && err != sql.ErrNoRows {
					return created, err
				}
				if err == nil {
					if err := recalculateCardEntry(*t.creditCardID, year, month); err != nil {
						return created, err
					}
				}
			}
		}

		// A card's own repayment entry is a stored snapshot: recalculateCardEntry
		// bakes in the *current* effective_amount of any decaying extra tagged to
		// the card (e.g. the auto-sundries buffer above) at the moment it runs,
		// but that extra keeps decaying live on every read afterwards
		// (effectiveEntryAmount) -- pure time passing never re-triggers a
		// recalculation, so the entry drifts stale from GetCardPaymentBreakdown's
		// always-live total until some unrelated write happens to touch this
		// card/period. The app calls /periods/generate before every entries fetch
		// (see Repository.loadPeriod), so refreshing unconditionally here --
		// not just when something new was created above -- keeps the two in sync
		// on every screen load instead of only self-healing on the next write.
		if isRepaymentItem {
			if err := recalculateCardEntry(*t.creditCardID, year, month); err != nil {
				return created, err
			}
		}
	}

	// Also materialize this calendar month's subscription instances. Note
	// (year, month) here is whatever period is currently being touched --
	// when called as a payment period it's "off" from the statement month
	// that actually feeds it, but Forecast/Grid sweep many consecutive
	// months, so every calendar month gets its own call eventually, and
	// each generated purchase recalculates whichever future entry it
	// belongs to regardless of which month triggered its generation.
	if _, err := generateRecurringCardPurchases(year, month); err != nil {
		return created, err
	}

	return created, nil
}

// generateRecurringCardPurchases creates this calendar month's card_purchases
// instance for each active recurring_card_purchases template (idempotent --
// see card_purchases' (recurring_purchase_id, purchase_date) unique
// constraint), then recalculates whichever payment-period entry each new
// instance affects.
func generateRecurringCardPurchases(year, month int) (int, error) {
	rows, err := database.Query(`
		SELECT id, credit_card_id, description, amount, day_of_month
		FROM recurring_card_purchases
		WHERE active = TRUE
		  AND (frequency = 'monthly' OR (frequency = 'annual' AND target_month = $1))`, month)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	type tmpl struct {
		id           int64
		creditCardID int64
		description  string
		amount       float64
		dayOfMonth   int
	}
	var templates []tmpl
	for rows.Next() {
		var t tmpl
		if err := rows.Scan(&t.id, &t.creditCardID, &t.description, &t.amount, &t.dayOfMonth); err != nil {
			return 0, err
		}
		templates = append(templates, t)
	}

	created := 0
	for _, t := range templates {
		day := t.dayOfMonth
		if lastDay := daysInMonth(year, month); day > lastDay {
			day = lastDay
		}
		date := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)

		var newID int64
		err := database.QueryRow(`
			INSERT INTO card_purchases (credit_card_id, description, amount, purchase_date, recurring_purchase_id)
			VALUES ($1,$2,$3,$4,$5)
			ON CONFLICT (recurring_purchase_id, purchase_date) DO NOTHING
			RETURNING id`,
			t.creditCardID, t.description, t.amount, date, t.id,
		).Scan(&newID)
		if err == sql.ErrNoRows {
			continue // already generated for this month
		}
		if err != nil {
			return created, err
		}
		created++

		card, err := getCreditCard(t.creditCardID)
		if err != nil {
			return created, err
		}
		py, pm := paymentPeriodFor(card, date)
		if err := recalculateCardEntry(t.creditCardID, py, pm); err != nil {
			return created, err
		}
	}
	return created, nil
}

func daysInMonth(year, month int) int {
	return time.Date(year, time.Month(month)+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

// threeMonthlyFires returns true when (year, month) is a multiple of 3 months
// from the anchor date's year/month and is on or after it.
func threeMonthlyFires(anchor time.Time, year, month int) bool {
	ay, am := anchor.Year(), int(anchor.Month())
	diff := (year*12 + month) - (ay*12 + am)
	return diff >= 0 && diff%3 == 0
}

// cycleLengthDays is the step between occurrences of a fixed-cycle frequency
// (four_weekly or weekly), anchored to a known occurrence date.
func cycleLengthDays(frequency string) int {
	if frequency == "weekly" {
		return 7
	}
	return 28
}

// fourWeeklyDaysInMonth returns the day-of-month of every anchor+28*k
// occurrence (k=0,1,2,...) that lands within calendar month (year, month), in
// order. A 28-day cycle is ~13 occurrences a year, not 12, so it drifts
// against calendar months: most months get exactly one, occasionally one
// gets two (when the drift "catches up") or none.
func fourWeeklyDaysInMonth(anchor time.Time, year, month int) []int {
	return cycleDaysInMonth(anchor, 28, year, month)
}

// cycleDaysInMonth returns the day-of-month of every anchor+step*k occurrence
// (k=0,1,2,...) that lands within calendar month (year, month), in order. The
// loop is bounded -- a 31-day month holds at most 31/step+1 occurrences, so
// 31/step+2 iterations is generous, not a risk of runaway (this codebase has
// already had one of those). Mirrors the Android client's own
// Util.cycleDaysInMonth, used there for display purposes only.
func cycleDaysInMonth(anchor time.Time, step, year, month int) []int {
	monthStart := time.Date(year, time.Month(month), 1, 0, 0, 0, 0, time.UTC)
	monthEnd := monthStart.AddDate(0, 1, 0)

	diffDays := int(monthStart.Sub(anchor).Hours() / 24)
	k := diffDays / step
	if diffDays%step != 0 && diffDays > 0 {
		k++ // round up to the first occurrence on/after monthStart
	}
	if k < 0 {
		k = 0
	}

	var days []int
	for i := 0; i < 31/step+2; i++ {
		occ := anchor.AddDate(0, 0, step*(k+i))
		if !occ.Before(monthStart) && occ.Before(monthEnd) {
			days = append(days, occ.Day())
		}
		if !occ.Before(monthEnd) {
			break
		}
	}
	return days
}

// realignFourWeeklyEntries resets every unpaid entry of four_weekly (or weekly) item id to
// the occurrence days its anchor_date actually gives for that entry's month:
// occurrence_seq N gets the Nth day, a month the drift now gives an extra
// occurrence gets a new entry, and an unpaid entry for an occurrence that no
// longer exists is removed. Paid entries are left alone. Without this, entries
// generated while the item had a different frequency or anchor (or stamped
// with the template's fixed due_day on save) keep the wrong day forever, since
// GeneratePeriodEntries only backfills a NULL due_day.
func realignFourWeeklyEntries(id int64) error {
	var t struct {
		categoryID    int64
		name          string
		itemType      string
		defaultAmount *float64
		anchorDate    time.Time
		creditCardID  *int64
		frequency     string
	}
	if err := database.QueryRow(`
		SELECT category_id, name, item_type, default_amount, anchor_date, credit_card_id, frequency
		FROM recurring_items WHERE id = $1 AND anchor_date IS NOT NULL`, id).
		Scan(&t.categoryID, &t.name, &t.itemType, &t.defaultAmount, &t.anchorDate, &t.creditCardID, &t.frequency); err != nil {
		return err
	}
	amount := 0.0
	if t.defaultAmount != nil {
		amount = *t.defaultAmount
	}

	rows, err := database.Query(`
		SELECT DISTINCT period_year, period_month FROM entries
		WHERE recurring_item_id = $1 AND actual_amount IS NULL`, id)
	if err != nil {
		return err
	}
	type period struct{ year, month int }
	var periods []period
	for rows.Next() {
		var p period
		if err := rows.Scan(&p.year, &p.month); err != nil {
			rows.Close()
			return err
		}
		periods = append(periods, p)
	}
	rows.Close()

	for _, p := range periods {
		days := cycleDaysInMonth(t.anchorDate, cycleLengthDays(t.frequency), p.year, p.month)
		for seq, day := range days {
			if _, err := database.Exec(`
				UPDATE entries SET due_day = $1
				WHERE recurring_item_id = $2 AND period_year = $3 AND period_month = $4
				  AND occurrence_seq = $5 AND actual_amount IS NULL`,
				day, id, p.year, p.month, seq); err != nil {
				return err
			}
			if _, err := database.Exec(`
				INSERT INTO entries (recurring_item_id, category_id, period_year, period_month, name, item_type, planned_amount, credit_card_id, due_day, occurrence_seq)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
				ON CONFLICT (recurring_item_id, period_year, period_month, occurrence_seq) DO NOTHING`,
				id, t.categoryID, p.year, p.month, t.name, t.itemType, amount, t.creditCardID, day, seq); err != nil {
				return err
			}
		}
		if _, err := database.Exec(`
			DELETE FROM entries
			WHERE recurring_item_id = $1 AND period_year = $2 AND period_month = $3
			  AND occurrence_seq >= $4 AND actual_amount IS NULL`,
			id, p.year, p.month, len(days)); err != nil {
			return err
		}
	}
	return nil
}

// lastWorkingDayOfMonth returns the last Monday-Friday of the given month.
func lastWorkingDayOfMonth(year, month int) int {
	last := time.Date(year, time.Month(month)+1, 0, 0, 0, 0, 0, time.UTC) // last day of month
	for last.Weekday() == time.Saturday || last.Weekday() == time.Sunday {
		last = last.AddDate(0, 0, -1)
	}
	return last.Day()
}

// ---- Recurring card purchases (subscription templates) ----

func GetRecurringCardPurchases(cardID int64) ([]RecurringCardPurchase, error) {
	rows, err := database.Query(`
		SELECT id, credit_card_id, description, amount, frequency, day_of_month, target_month, active
		FROM recurring_card_purchases WHERE credit_card_id = $1 ORDER BY description`, cardID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RecurringCardPurchase
	for rows.Next() {
		var r RecurringCardPurchase
		if err := rows.Scan(&r.ID, &r.CreditCardID, &r.Description, &r.Amount, &r.Frequency, &r.DayOfMonth, &r.TargetMonth, &r.Active); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

func AddRecurringCardPurchase(r RecurringCardPurchase) (int64, error) {
	var id int64
	err := database.QueryRow(`
		INSERT INTO recurring_card_purchases (credit_card_id, description, amount, frequency, day_of_month, target_month, active)
		VALUES ($1,$2,$3,$4,$5,$6,$7) RETURNING id`,
		r.CreditCardID, r.Description, r.Amount, r.Frequency, r.DayOfMonth, r.TargetMonth, r.Active,
	).Scan(&id)
	return id, err
}

func UpdateRecurringCardPurchase(id int64, r RecurringCardPurchase) error {
	_, err := database.Exec(`
		UPDATE recurring_card_purchases SET
			description=$2, amount=$3, frequency=$4, day_of_month=$5, target_month=$6, active=$7
		WHERE id=$1`,
		id, r.Description, r.Amount, r.Frequency, r.DayOfMonth, r.TargetMonth, r.Active,
	)
	return err
}

func DeleteRecurringCardPurchase(id int64) error {
	_, err := database.Exec(`DELETE FROM recurring_card_purchases WHERE id=$1`, id)
	return err
}

// ---- Card checkpoints ----

type CardCheckpoint struct {
	ID           int64   `json:"id"`
	CreditCardID int64   `json:"credit_card_id"`
	PeriodYear   int     `json:"period_year"`
	PeriodMonth  int     `json:"period_month"`
	PeriodDay    int     `json:"period_day"`
	Balance      float64 `json:"balance"`
}

func GetCardCheckpoints(creditCardID int64) ([]CardCheckpoint, error) {
	rows, err := database.Query(`
		SELECT id, credit_card_id, period_year, period_month, period_day, balance
		FROM card_checkpoints WHERE credit_card_id = $1
		ORDER BY period_year, period_month, period_day`, creditCardID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CardCheckpoint
	for rows.Next() {
		var c CardCheckpoint
		if err := rows.Scan(&c.ID, &c.CreditCardID, &c.PeriodYear, &c.PeriodMonth, &c.PeriodDay, &c.Balance); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// AddCardCheckpoint records (or replaces) a checkpoint, then recalculates
// whichever payment-period entry it now anchors -- otherwise the checkpoint
// would sit unused until some unrelated purchase edit happened to trigger a
// recalculation of that period.
// AddCardCheckpoint records (or replaces) a checkpoint, recalculates the
// payment period it now anchors, and also returns any card-tagged one-off
// entries (e.g. a decaying sundries buffer) already sitting in that same
// period -- likely redundant now that a fresh, verified balance covers it,
// so the caller can offer to remove them instead of them being silently
// forgotten and double-counted (this has bitten the user twice already).
func AddCardCheckpoint(creditCardID int64, year, month, day int, balance float64) (int64, []Entry, error) {
	var id int64
	err := database.QueryRow(`
		INSERT INTO card_checkpoints (credit_card_id, period_year, period_month, period_day, balance)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (credit_card_id, period_year, period_month, period_day) DO UPDATE SET balance = $5
		RETURNING id`,
		creditCardID, year, month, day, balance,
	).Scan(&id)
	if err != nil {
		return id, nil, err
	}
	if err := recalculateCheckpointPeriod(creditCardID, year, month, day); err != nil {
		return id, nil, err
	}

	card, err := getCreditCard(creditCardID)
	if err != nil {
		return id, nil, err
	}
	checkpointDate := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
	py, pm := checkpointPaymentPeriod(card, checkpointDate)
	oneOffs, err := GetCardTaggedOneOffs(creditCardID, py, pm)
	if err != nil {
		return id, nil, err
	}
	return id, oneOffs, nil
}

// GetCardTaggedOneOffs returns one-off entries (recurring_item_id IS NULL)
// tagged with this card for the given payment period -- other than holiday
// buffers, which a checkpoint never makes redundant (their days still to
// come aren't on the card yet, and the days already spent have counted
// back out of the buffer), and present allowances, which only ever hold
// what hasn't been spent yet.
func GetCardTaggedOneOffs(cardID int64, year, month int) ([]Entry, error) {
	rows, err := database.Query(`
		SELECT id, recurring_item_id, category_id, period_year, period_month,
		       name, item_type, planned_amount, actual_amount, status, credit_card_id, due_day,
		       decay_per_week, decay_start_date, decay_end_date, auto_sundries, decay_per_day, holiday_id
		FROM entries WHERE credit_card_id = $1 AND recurring_item_id IS NULL
		AND period_year = $2 AND period_month = $3 AND holiday_id IS NULL AND present_occasion_id IS NULL
		AND due_day IS NULL
		ORDER BY id`, cardID, year, month)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var e Entry
		if err := rows.Scan(&e.ID, &e.RecurringItemID, &e.CategoryID, &e.PeriodYear, &e.PeriodMonth,
			&e.Name, &e.ItemType, &e.PlannedAmount, &e.ActualAmount, &e.Status, &e.CreditCardID, &e.DueDay,
			&e.DecayPerWeek, &e.DecayStartDate, &e.DecayEndDate, &e.AutoSundries, &e.DecayPerDay, &e.HolidayID); err != nil {
			return nil, err
		}
		e.EffectiveAmount = effectiveEntryAmount(e.PlannedAmount, e.ActualAmount, e.DecayPerWeek, e.DecayStartDate, e.DecayEndDate, e.DecayPerDay)
		out = append(out, e)
	}
	return out, nil
}

// stepBackMonths steps (year, month) back by n calendar months.
func stepBackMonths(year, month, n int) (int, int) {
	for i := 0; i < n; i++ {
		year, month = prevPeriod(year, month)
	}
	return year, month
}

func scanCardTaggedEntries(rows *sql.Rows) ([]Entry, error) {
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var e Entry
		if err := rows.Scan(&e.ID, &e.RecurringItemID, &e.CategoryID, &e.PeriodYear, &e.PeriodMonth,
			&e.Name, &e.ItemType, &e.PlannedAmount, &e.ActualAmount, &e.Status, &e.CreditCardID, &e.DueDay,
			&e.DecayPerWeek, &e.DecayStartDate, &e.DecayEndDate, &e.AutoSundries, &e.DecayPerDay, &e.HolidayID); err != nil {
			return nil, err
		}
		e.EffectiveAmount = effectiveEntryAmount(e.PlannedAmount, e.ActualAmount, e.DecayPerWeek, e.DecayStartDate, e.DecayEndDate, e.DecayPerDay)
		out = append(out, e)
	}
	return out, nil
}

// cardTaggedExtraDate is the calendar date a card-tagged entry lands on the
// card (its period plus due_day, clamped to the month's length) -- a
// recurring item's natural occurrence, or a one-off added on the day it's
// charged (e.g. a car service on the 14th). ok=false for an entry with no
// due_day (a sundries/holiday/presents buffer), which is filed directly
// under the payment period it belongs to instead.
func cardTaggedExtraDate(e Entry) (date time.Time, ok bool) {
	if e.DueDay == nil {
		return time.Time{}, false
	}
	day := *e.DueDay
	if last := daysInMonth(e.PeriodYear, e.PeriodMonth); day > last {
		day = last
	}
	return time.Date(e.PeriodYear, time.Month(e.PeriodMonth), day, 0, 0, 0, 0, time.UTC), true
}

// extraCoveredByCheckpoint reports whether a card-tagged extra is already
// baked into a checkpoint's balance -- the same rule a card_purchases row
// gets (dated on or before the checkpoint = already posted), so it isn't
// added on top a second time. Only dated extras qualify; a sundries buffer
// is pro-rated against the checkpoint separately (see
// adjustAutoSundriesForCheckpoint), and other undated buffers aren't placed.
func extraCoveredByCheckpoint(e Entry, checkpointDate time.Time) bool {
	date, ok := cardTaggedExtraDate(e)
	return ok && !date.After(checkpointDate)
}

// GetCardTaggedExtras returns every entry folded into this card's bill for
// the given payment period that isn't that same card's own designated
// repayment entry -- true one-offs (a decaying sundries buffer) as well as
// any other recurring item merely labelled with this card (e.g. a recurring
// purchase actually paid via it, like a quarterly vet-meds order) rather
// than being the card's repayment template itself. This is the broadened
// set folded into the card's own bill total (see sumPurchasesForPeriod,
// GetCardPaymentBreakdown) -- deliberately not used for AddCardCheckpoint's
// "these might be redundant now" hint, which must stay scoped to
// GetCardTaggedOneOffs's narrower true-one-offs-only set.
//
// An undated entry (due_day IS NULL -- a sundries, holiday or presents
// buffer) is already stored under the payment period it belongs to, so it's
// matched directly. A dated one -- a card-tagged recurring item's entry
// (generated at whatever calendar month it naturally recurs in), or a one-off
// added on the day it's charged -- is stored under its own calendar month,
// due_day as-is, with no statement-cycle translation (so the Cashflow tab
// still shows it on its own date) -- so it's folded in based on which
// payment period paymentPeriodFor attributes a same-day charge to, not its
// raw period_year/period_month. paymentPeriodFor only ever pushes a date
// forward by the statement-day check (0 or 1 month) plus
// payment_due_month_offset months, so an entry whose payment period is
// (year, month) can only have its natural period at (year, month) stepped
// back by offset, or by offset+1 -- never further -- so only those two
// candidate periods need to be queried.
func GetCardTaggedExtras(cardID int64, year, month int) ([]Entry, error) {
	card, err := getCreditCard(cardID)
	if err != nil {
		return nil, err
	}
	repaymentItemID := int64(-1) // sentinel: no repayment item tagged to this card
	if item, found, ferr := recurringItemForCard(cardID); ferr == nil && found {
		repaymentItemID = item.id
	}

	undatedRows, err := database.Query(`
		SELECT id, recurring_item_id, category_id, period_year, period_month,
		       name, item_type, planned_amount, actual_amount, status, credit_card_id, due_day,
		       decay_per_week, decay_start_date, decay_end_date, auto_sundries, decay_per_day, holiday_id
		FROM entries WHERE credit_card_id = $1 AND due_day IS NULL
		AND recurring_item_id IS DISTINCT FROM $2
		AND period_year = $3 AND period_month = $4
		ORDER BY id`, cardID, repaymentItemID, year, month)
	if err != nil {
		return nil, err
	}
	out, err := scanCardTaggedEntries(undatedRows)
	if err != nil {
		return nil, err
	}

	y1, m1 := stepBackMonths(year, month, card.PaymentDueMonthOffset)
	y2, m2 := prevPeriod(y1, m1)
	datedRows, err := database.Query(`
		SELECT id, recurring_item_id, category_id, period_year, period_month,
		       name, item_type, planned_amount, actual_amount, status, credit_card_id, due_day,
		       decay_per_week, decay_start_date, decay_end_date, auto_sundries, decay_per_day, holiday_id
		FROM entries WHERE credit_card_id = $1 AND due_day IS NOT NULL
		AND recurring_item_id IS DISTINCT FROM $2
		AND ((period_year=$3 AND period_month=$4) OR (period_year=$5 AND period_month=$6))
		ORDER BY period_year, period_month, due_day, id`, cardID, repaymentItemID, y1, m1, y2, m2)
	if err != nil {
		return nil, err
	}
	candidates, err := scanCardTaggedEntries(datedRows)
	if err != nil {
		return nil, err
	}
	for _, e := range candidates {
		date, _ := cardTaggedExtraDate(e)
		py, pm := paymentPeriodFor(card, date)
		if py == year && pm == month {
			out = append(out, e)
		}
	}
	return out, nil
}

// DeleteCardCheckpoint removes a checkpoint, then recalculates the payment
// period it used to anchor so that period falls back to summing its
// purchases (or an earlier/no checkpoint) instead of keeping the stale total.
func DeleteCardCheckpoint(id int64) error {
	var creditCardID int64
	var year, month, day int
	err := database.QueryRow(`
		SELECT credit_card_id, period_year, period_month, period_day FROM card_checkpoints WHERE id=$1`, id,
	).Scan(&creditCardID, &year, &month, &day)
	if err != nil {
		return err
	}
	if _, err := database.Exec(`DELETE FROM card_checkpoints WHERE id=$1`, id); err != nil {
		return err
	}
	return recalculateCheckpointPeriod(creditCardID, year, month, day)
}

// CurrentCardBalance estimates what's currently owed on a card right now:
// the most recent checkpoint recorded for it (any period -- unlike
// latestCardCheckpointForPeriod, which is deliberately period-scoped), minus
// this card's own fixed-installment payments actually incurred since that
// checkpoint's date, plus any purchases charged to the card since that
// date -- both of which a checkpoint, being a single point-in-time snapshot,
// doesn't yet reflect. Intended for carries_balance cards (a revolving
// balance paid down by a fixed monthly amount), where the period payment
// itself no longer tracks the real balance -- see recalculateCardEntry.
// Returns found=false if the card has no checkpoint recorded yet.
func CurrentCardBalance(cardID int64) (balance float64, found bool, err error) {
	var cp CardCheckpoint
	err = database.QueryRow(`
		SELECT id, credit_card_id, period_year, period_month, period_day, balance
		FROM card_checkpoints WHERE credit_card_id = $1
		ORDER BY period_year DESC, period_month DESC, period_day DESC, id DESC LIMIT 1`, cardID,
	).Scan(&cp.ID, &cp.CreditCardID, &cp.PeriodYear, &cp.PeriodMonth, &cp.PeriodDay, &cp.Balance)
	if err == sql.ErrNoRows {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	checkpointDate := time.Date(cp.PeriodYear, time.Month(cp.PeriodMonth), cp.PeriodDay, 0, 0, 0, 0, time.UTC)
	balance = cp.Balance

	item, itemFound, err := recurringItemForCard(cardID)
	if err != nil {
		return 0, false, err
	}
	if itemFound {
		rows, err := database.Query(`
			SELECT planned_amount, actual_amount, decay_per_week, decay_start_date, decay_end_date, decay_per_day
			FROM entries
			WHERE recurring_item_id = $1 AND status = 'incurred' AND incurred_date > $2`,
			item.id, checkpointDate)
		if err != nil {
			return 0, false, err
		}
		for rows.Next() {
			var plannedAmount float64
			var actualAmount *float64
			var decayPerWeek *float64
			var decayStartDate *time.Time
			var decayEndDate *time.Time
			var decayPerDay *float64
			if err := rows.Scan(&plannedAmount, &actualAmount, &decayPerWeek, &decayStartDate, &decayEndDate, &decayPerDay); err != nil {
				rows.Close()
				return 0, false, err
			}
			balance -= effectiveEntryAmount(plannedAmount, actualAmount, decayPerWeek, decayStartDate, decayEndDate, decayPerDay)
		}
		rows.Close()
	}

	purchaseRows, err := database.Query(`
		SELECT amount FROM card_purchases WHERE credit_card_id = $1 AND purchase_date > $2`,
		cardID, checkpointDate)
	if err != nil {
		return 0, false, err
	}
	defer purchaseRows.Close()
	for purchaseRows.Next() {
		var amount float64
		if err := purchaseRows.Scan(&amount); err != nil {
			return 0, false, err
		}
		balance += amount
	}
	return balance, true, nil
}

// recalculateCheckpointPeriod recalculates the payment-period entry that a
// checkpoint dated (year, month, day) falls into, using the same
// checkpointPaymentPeriod rule.
func recalculateCheckpointPeriod(creditCardID int64, year, month, day int) error {
	card, err := getCreditCard(creditCardID)
	if err != nil {
		return err
	}
	checkpointDate := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
	py, pm := checkpointPaymentPeriod(card, checkpointDate)
	if err := adjustAutoSundriesForCheckpoint(card, py, pm); err != nil {
		return err
	}
	return recalculateCardEntry(creditCardID, py, pm)
}

// adjustAutoSundriesForCheckpoint re-sizes an already-generated auto-sundries
// buffer (see GeneratePeriodEntries) for (year, month) when a checkpoint is
// added, changed, or removed for that same period after the buffer was
// created -- GeneratePeriodEntries only sizes it once, at creation, via its
// ON CONFLICT DO NOTHING idempotency, so a checkpoint arriving later would
// otherwise leave a stale, un-prorated buffer sitting on top of it. No-op if
// this period never got an auto buffer in the first place; deletes it
// outright if the checkpoint now covers the whole remaining window.
func adjustAutoSundriesForCheckpoint(card CreditCard, year, month int) error {
	var entryID int64
	var decayPerWeek *float64
	err := database.QueryRow(`
		SELECT id, decay_per_week FROM entries
		WHERE credit_card_id=$1 AND period_year=$2 AND period_month=$3 AND auto_sundries`,
		card.ID, year, month,
	).Scan(&entryID, &decayPerWeek)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}

	checkpoint, hasCheckpoint, err := latestCardCheckpointForPeriod(card, year, month)
	if err != nil {
		return err
	}
	if !hasCheckpoint {
		// The period's last checkpoint was just deleted: put the buffer back
		// to the full, un-prorated size GeneratePeriodEntries would have
		// created, rather than leaving it sized for a checkpoint that no
		// longer exists.
		return restoreFullAutoSundries(card, year, month, entryID)
	}
	checkpointDate := time.Date(checkpoint.PeriodYear, time.Month(checkpoint.PeriodMonth), checkpoint.PeriodDay, 0, 0, 0, 0, time.UTC)
	amount, decayStart, ok := proRatedSundries(card, year, month, decayPerWeek, checkpointDate)
	if !ok {
		_, err := database.Exec(`DELETE FROM entries WHERE id=$1`, entryID)
		return err
	}
	_, err = database.Exec(`UPDATE entries SET planned_amount=$2, decay_start_date=$3, decay_end_date=$4 WHERE id=$1`,
		entryID, amount, decayStart, windowEndForPeriod(card, year, month))
	return err
}

// restoreFullAutoSundries resets an auto-sundries buffer to the card's
// current sundries_amount/sundries_decay_per_week over the whole statement
// window, as GeneratePeriodEntries sizes one with no checkpoint. No-op if
// the card no longer has sundries configured.
func restoreFullAutoSundries(card CreditCard, year, month int, entryID int64) error {
	var amount sql.NullFloat64
	var decayPerWeek *float64
	err := database.QueryRow(`
		SELECT sundries_amount, sundries_decay_per_week FROM recurring_items
		WHERE credit_card_id = $1 AND active = TRUE AND sundries_amount IS NOT NULL
		ORDER BY id LIMIT 1`, card.ID,
	).Scan(&amount, &decayPerWeek)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = database.Exec(`UPDATE entries SET planned_amount=$2, decay_per_week=$3, decay_start_date=$4, decay_end_date=$5 WHERE id=$1`,
		entryID, amount.Float64, decayPerWeek, windowStartForPeriod(card, year, month), windowEndForPeriod(card, year, month))
	return err
}

// ---- Balance checkpoints ----

func GetCheckpoints() ([]BalanceCheckpoint, error) {
	rows, err := database.Query(`
		SELECT id, period_year, period_month, period_day, balance FROM balance_checkpoints
		ORDER BY period_year, period_month, period_day`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BalanceCheckpoint
	for rows.Next() {
		var c BalanceCheckpoint
		if err := rows.Scan(&c.ID, &c.PeriodYear, &c.PeriodMonth, &c.PeriodDay, &c.Balance); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// AddCheckpoint records (or replaces) the known balance for a specific day,
// e.g. after checking the real bank app mid-month.
func AddCheckpoint(year, month, day int, balance float64) (int64, error) {
	var id int64
	err := database.QueryRow(`
		INSERT INTO balance_checkpoints (period_year, period_month, period_day, balance)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (period_year, period_month, period_day) DO UPDATE SET balance = $4
		RETURNING id`,
		year, month, day, balance,
	).Scan(&id)
	return id, err
}

// latestCheckpointAtOrBefore finds the most recent checkpoint at or before
// (year, month) to use as the forecast's starting point. Any checkpoint
// within the requested month qualifies (day is ignored for month-level forecasts).
func latestCheckpointAtOrBefore(year, month int) (BalanceCheckpoint, bool, error) {
	var c BalanceCheckpoint
	err := database.QueryRow(`
		SELECT id, period_year, period_month, period_day, balance FROM balance_checkpoints
		WHERE period_year < $1 OR (period_year = $1 AND period_month <= $2)
		ORDER BY period_year DESC, period_month DESC, period_day DESC
		LIMIT 1`, year, month,
	).Scan(&c.ID, &c.PeriodYear, &c.PeriodMonth, &c.PeriodDay, &c.Balance)
	if err == sql.ErrNoRows {
		return BalanceCheckpoint{}, false, nil
	}
	return c, err == nil, err
}

// ---- Forecast ----

// periodNet returns income, expense, savings totals for one period, using
// actual_amount where the entry is incurred and planned_amount otherwise.
// Materializes the period's entries from templates first (idempotent) so
// forecasting a month nobody has opened yet still reflects the templates,
// instead of silently showing zero until someone visits it.
func periodNet(year, month int) (income, expense, savings float64, err error) {
	return periodNetFrom(year, month, 0)
}

// periodNetFrom is like periodNet but only counts entries with due_day >= fromDay
// (entries with no due_day are always counted). Used to avoid double-counting
// pre-checkpoint entries when the checkpoint falls within the month.
func periodNetFrom(year, month, fromDay int) (income, expense, savings float64, err error) {
	if _, err := GeneratePeriodEntries(year, month); err != nil {
		return 0, 0, 0, err
	}

	// Any entry tagged with a credit card, other than that same card's own
	// designated repayment item (found the same way recurringItemForCard
	// does), is folded into that card's own bill by
	// sumPurchasesForPeriod/GetCardTaggedExtras instead -- excluded here so
	// it isn't also counted directly against cash. This is deliberately not
	// just "recurring_item_id IS NULL" -- a recurring item can be tagged with
	// a card purely as a label (e.g. a recurring purchase actually paid via
	// that card) without being the card's own repayment template.
	var rows *sql.Rows
	if fromDay <= 0 {
		rows, err = database.Query(`
			SELECT item_type, planned_amount, actual_amount, decay_per_week, decay_start_date, decay_end_date, decay_per_day
			FROM entries WHERE period_year=$1 AND period_month=$2
			AND (
				credit_card_id IS NULL
				OR recurring_item_id = (
					SELECT ri.id FROM recurring_items ri
					WHERE ri.credit_card_id = entries.credit_card_id AND ri.frequency = 'monthly' AND ri.active = TRUE
					ORDER BY ri.id LIMIT 1
				)
			)`, year, month)
	} else {
		// Exclude entries already incurred on the checkpoint day — they are baked
		// into the checkpoint balance and must not be counted again. Also exclude
		// anything incurred strictly before the checkpoint date regardless of its
		// due_day -- e.g. paid a few days early -- since a checkpoint taken after
		// that already reflects it in the real bank balance.
		checkpointDate := time.Date(year, time.Month(month), fromDay, 0, 0, 0, 0, time.UTC)
		rows, err = database.Query(`
			SELECT item_type, planned_amount, actual_amount, decay_per_week, decay_start_date, decay_end_date, decay_per_day
			FROM entries WHERE period_year=$1 AND period_month=$2
			AND (
				credit_card_id IS NULL
				OR recurring_item_id = (
					SELECT ri.id FROM recurring_items ri
					WHERE ri.credit_card_id = entries.credit_card_id AND ri.frequency = 'monthly' AND ri.active = TRUE
					ORDER BY ri.id LIMIT 1
				)
			)
			AND (
				due_day IS NULL
				OR due_day > $3
				OR (due_day = $3 AND (status IS NULL OR status != 'incurred'))
			)
			AND NOT (status = 'incurred' AND incurred_date IS NOT NULL AND incurred_date <= $4)`,
			year, month, fromDay, checkpointDate)
	}
	if err != nil {
		return 0, 0, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var itemType string
		var plannedAmount float64
		var actualAmount *float64
		var decayPerWeek *float64
		var decayStartDate *time.Time
		var decayEndDate *time.Time
		var decayPerDay *float64
		if err := rows.Scan(&itemType, &plannedAmount, &actualAmount, &decayPerWeek, &decayStartDate, &decayEndDate, &decayPerDay); err != nil {
			return 0, 0, 0, err
		}
		amount := effectiveEntryAmount(plannedAmount, actualAmount, decayPerWeek, decayStartDate, decayEndDate, decayPerDay)
		switch itemType {
		case "income":
			income += amount
		case "expense":
			expense += amount
		case "savings":
			savings += amount
		}
	}
	return income, expense, savings, nil
}

// nextPeriod/prevPeriod step a (year, month) pair by one calendar month.
func nextPeriod(year, month int) (int, int) {
	month++
	if month > 12 {
		month = 1
		year++
	}
	return year, month
}

// Forecast computes the brought-forward/carried-forward summary for a
// single period by walking forward from the configured opening balance.
// (Cashflow history is short-lived in practice -- a handful of years at
// most -- so this is simple and always consistent, never stored/drifted.)
func Forecast(year, month int) (ForecastSummary, error) {
	checkpoint, found, err := latestCheckpointAtOrBefore(year, month)
	if err != nil {
		return ForecastSummary{}, err
	}
	if !found {
		return ForecastSummary{}, errors.New("no balance checkpoint at or before this period -- add one via POST /checkpoints")
	}

	balance := checkpoint.Balance
	y, m := checkpoint.PeriodYear, checkpoint.PeriodMonth
	for y < year || (y == year && m < month) {
		var inc, exp, sav float64
		if y == checkpoint.PeriodYear && m == checkpoint.PeriodMonth {
			inc, exp, sav, err = periodNetFrom(y, m, checkpoint.PeriodDay)
		} else {
			inc, exp, sav, err = periodNet(y, m)
		}
		if err != nil {
			return ForecastSummary{}, err
		}
		balance += inc - exp - sav
		y, m = nextPeriod(y, m)
	}

	// Display totals use the full month; carried-forward only counts post-checkpoint entries.
	inc, exp, sav, err := periodNet(year, month)
	if err != nil {
		return ForecastSummary{}, err
	}
	cfInc, cfExp, cfSav := inc, exp, sav
	if year == checkpoint.PeriodYear && month == checkpoint.PeriodMonth {
		cfInc, cfExp, cfSav, err = periodNetFrom(year, month, checkpoint.PeriodDay)
		if err != nil {
			return ForecastSummary{}, err
		}
	}
	return ForecastSummary{
		PeriodYear:     year,
		PeriodMonth:    month,
		BroughtForward: balance,
		Income:         inc,
		Expense:        exp,
		Savings:        sav,
		CarriedForward: balance + cfInc - cfExp - cfSav,
	}, nil
}

type ForecastDanger struct {
	PeriodYear     int     `json:"period_year"`
	PeriodMonth    int     `json:"period_month"`
	BroughtForward float64 `json:"brought_forward"`
	MinBalance     float64 `json:"min_balance"`     // lowest intra-month running balance
	MinBalanceDay  int     `json:"min_balance_day"` // day of month when minimum occurs
	CarriedForward float64 `json:"carried_forward"`
	// When MinBalance < 0, LowDays is the below-£0 streak containing
	// MinBalanceDay (which can span months either side of this one).
	// Otherwise (a low that never actually goes negative), LowDays is how
	// many days MinBalanceDay's low point persists until the next in-payment
	// (an income entry) lifts the balance back up. Either way, LowOngoing
	// means the answer wasn't found within the lookahead window, so LowDays
	// is a lower bound. See ForecastDangerRange.
	LowDays    int  `json:"low_days"`
	LowOngoing bool `json:"low_ongoing"`
}

// dayBalance is one point in a period's running-balance trace -- the
// balance immediately after processing the entry due on that day, and that
// entry's item_type. Used to find how long a month's low point persists
// until the next in-payment lifts it (see ForecastDangerRange), since the
// min/carried values alone don't preserve enough of the walk to find that.
type dayBalance struct {
	day      int
	balance  float64
	itemType string
}

// periodMinBalance walks entries in (year, month) from startBalance and
// returns the minimum running balance reached plus the day it first occurs.
// Pass fromDay=0 to include all entries. Entries with no due_day are treated
// as day 0 (counted first). When fromDay is a checkpoint day, an entry due
// exactly on it that's already incurred is skipped -- already reflected in
// startBalance -- matching periodNetFrom.
//
// trackMinFromDay (>= fromDay) lets the minimum-tracking window start later
// than the summation itself -- e.g. "today", so a dip that already happened
// and was survived doesn't get reported as still-upcoming danger. Every
// entry from fromDay onward still gets summed either way, so carried (the
// period's true closing balance, chained into next period's brought-forward)
// is unaffected by where tracking starts.
//
// trace is every entry's (day, balance-after) point in day order, for the
// full fromDay-onward walk regardless of trackMinFromDay -- callers that
// only need min/carried can ignore it.
func periodMinBalance(year, month, fromDay, trackMinFromDay int, startBalance float64) (minBalance float64, minDay int, carried float64, trace []dayBalance, err error) {
	if _, err = GeneratePeriodEntries(year, month); err != nil {
		return
	}
	// Any entry tagged with a credit card, other than that same card's own
	// designated repayment item, is folded into that card's own bill by
	// sumPurchasesForPeriod/GetCardTaggedExtras instead -- excluded here,
	// same as periodNetFrom.
	var rows *sql.Rows
	if fromDay <= 0 {
		rows, err = database.Query(`
			SELECT item_type, planned_amount, actual_amount, decay_per_week, decay_start_date, decay_end_date, decay_per_day, COALESCE(due_day, 0)
			FROM entries WHERE period_year=$1 AND period_month=$2
			AND (
				credit_card_id IS NULL
				OR recurring_item_id = (
					SELECT ri.id FROM recurring_items ri
					WHERE ri.credit_card_id = entries.credit_card_id AND ri.frequency = 'monthly' AND ri.active = TRUE
					ORDER BY ri.id LIMIT 1
				)
			)
			ORDER BY COALESCE(due_day, 0)`, year, month)
	} else {
		// Exclude entries already incurred on the checkpoint day — they are baked
		// into startBalance (the checkpoint balance) and must not be counted again.
		// Mirrors periodNetFrom's exclusion rule exactly, including the
		// incurred-before-the-checkpoint-date case (e.g. paid a few days early).
		checkpointDate := time.Date(year, time.Month(month), fromDay, 0, 0, 0, 0, time.UTC)
		rows, err = database.Query(`
			SELECT item_type, planned_amount, actual_amount, decay_per_week, decay_start_date, decay_end_date, decay_per_day, COALESCE(due_day, 0)
			FROM entries WHERE period_year=$1 AND period_month=$2
			AND (
				credit_card_id IS NULL
				OR recurring_item_id = (
					SELECT ri.id FROM recurring_items ri
					WHERE ri.credit_card_id = entries.credit_card_id AND ri.frequency = 'monthly' AND ri.active = TRUE
					ORDER BY ri.id LIMIT 1
				)
			)
			AND (
				due_day IS NULL
				OR due_day > $3
				OR (due_day = $3 AND (status IS NULL OR status != 'incurred'))
			)
			AND NOT (status = 'incurred' AND incurred_date IS NOT NULL AND incurred_date <= $4)
			ORDER BY COALESCE(due_day, 0)`, year, month, fromDay, checkpointDate)
	}
	if err != nil {
		return
	}
	defer rows.Close()
	balance := startBalance
	tracking := trackMinFromDay <= fromDay
	if tracking {
		minBalance = startBalance
	}
	minDay = 0
	for rows.Next() {
		var itemType string
		var plannedAmount float64
		var actualAmount *float64
		var decayPerWeek *float64
		var decayStartDate *time.Time
		var decayEndDate *time.Time
		var decayPerDay *float64
		var day int
		if rows.Scan(&itemType, &plannedAmount, &actualAmount, &decayPerWeek, &decayStartDate, &decayEndDate, &decayPerDay, &day) != nil {
			continue
		}
		amount := effectiveEntryAmount(plannedAmount, actualAmount, decayPerWeek, decayStartDate, decayEndDate, decayPerDay)
		if itemType == "income" {
			balance += amount
		} else {
			balance -= amount
		}
		trace = append(trace, dayBalance{day: day, balance: balance, itemType: itemType})
		if !tracking && day >= trackMinFromDay {
			tracking = true
			minBalance = balance
			minDay = day
		}
		if tracking && balance < minBalance {
			minBalance = balance
			minDay = day
		}
	}
	if !tracking {
		// Nothing left at/after trackMinFromDay -- balance won't dip further this period.
		minBalance = balance
		minDay = trackMinFromDay
	}
	carried = balance
	return
}

// ForecastDangerRange computes the intra-month minimum balance for each of
// the next `count` months starting at (fromYear, fromMonth).
func ForecastDangerRange(fromYear, fromMonth, count int) ([]ForecastDanger, error) {
	checkpoint, found, err := latestCheckpointAtOrBefore(fromYear, fromMonth)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("no balance checkpoint at or before this period -- add one via POST /checkpoints")
	}

	// Walk forward from the checkpoint to the start of the requested range.
	balance := checkpoint.Balance
	y, m := checkpoint.PeriodYear, checkpoint.PeriodMonth
	for y < fromYear || (y == fromYear && m < fromMonth) {
		var inc, exp, sav float64
		if y == checkpoint.PeriodYear && m == checkpoint.PeriodMonth {
			inc, exp, sav, err = periodNetFrom(y, m, checkpoint.PeriodDay)
		} else {
			inc, exp, sav, err = periodNet(y, m)
		}
		if err != nil {
			return nil, err
		}
		balance += inc - exp - sav
		y, m = nextPeriod(y, m)
	}

	now := time.Now()
	todayYear, todayMonth, todayDay := now.Year(), int(now.Month()), now.Day()

	// Walk twice the requested range -- the extra months are lookahead only,
	// used to find where a below-£0 streak still open at the end of the
	// requested window eventually recovers (or give up and report it as
	// ongoing). They're never returned as rows themselves.
	type monthResult struct {
		year, month         int
		bf, minBal, carried float64
		minDay              int
		trace               []dayBalance
	}
	total := count * 2
	results := make([]monthResult, 0, total)
	for i := 0; i < total; i++ {
		bf := balance
		// For the checkpoint's own month, start from the checkpoint balance and
		// only walk entries from the checkpoint day forward — past entries are
		// already reflected in the checkpoint balance.
		fromDay := 0
		startBal := balance
		if y == checkpoint.PeriodYear && m == checkpoint.PeriodMonth {
			fromDay = checkpoint.PeriodDay
			startBal = checkpoint.Balance
		}
		// For today's own month, don't report a dip that already happened and
		// was survived -- only track the minimum from today onward.
		trackMinFromDay := fromDay
		if y == todayYear && m == todayMonth && todayDay > trackMinFromDay {
			trackMinFromDay = todayDay
		}
		minBal, minDay, carried, trace, err := periodMinBalance(y, m, fromDay, trackMinFromDay, startBal)
		if err != nil {
			return nil, err
		}
		results = append(results, monthResult{year: y, month: m, bf: bf, minBal: minBal, carried: carried, minDay: minDay, trace: trace})
		balance = carried
		y, m = nextPeriod(y, m)
	}

	// Single continuous walk across every month's trace to find each
	// below-£0 streak's start/end -- a dip can span months, so this can't be
	// derived independently per month the way MinBalance is.
	type lowStreak struct {
		start, end time.Time
		ongoing    bool
	}
	var streaks []lowStreak
	var belowSince *time.Time
	var lastDate time.Time
	for _, r := range results {
		for _, pt := range r.trace {
			day := pt.day
			if day == 0 {
				day = 1
			}
			date := time.Date(r.year, time.Month(r.month), day, 0, 0, 0, 0, time.UTC)
			lastDate = date
			if pt.balance < 0 {
				if belowSince == nil {
					d := date
					belowSince = &d
				}
			} else if belowSince != nil {
				streaks = append(streaks, lowStreak{start: *belowSince, end: date})
				belowSince = nil
			}
		}
	}
	if belowSince != nil {
		streaks = append(streaks, lowStreak{start: *belowSince, end: lastDate, ongoing: true})
	}

	// Flatten every month's trace into one chronological sequence, recording
	// where each month's own trace starts within it, so a non-negative low's
	// forward search (below) can cross into later months looking for the
	// in-payment that lifts it.
	type tracePoint struct {
		date     time.Time
		balance  float64
		itemType string
	}
	var flat []tracePoint
	monthStart := make([]int, len(results)+1)
	for i, r := range results {
		monthStart[i] = len(flat)
		for _, pt := range r.trace {
			day := pt.day
			if day == 0 {
				day = 1
			}
			flat = append(flat, tracePoint{
				date:     time.Date(r.year, time.Month(r.month), day, 0, 0, 0, 0, time.UTC),
				balance:  pt.balance,
				itemType: pt.itemType,
			})
		}
	}
	monthStart[len(results)] = len(flat)

	out := make([]ForecastDanger, 0, count)
	for i, r := range results[:count] {
		fd := ForecastDanger{
			PeriodYear: r.year, PeriodMonth: r.month,
			BroughtForward: r.bf,
			MinBalance:     r.minBal,
			MinBalanceDay:  r.minDay,
			CarriedForward: r.carried,
		}

		day := r.minDay
		if day == 0 {
			day = 1
		}
		minDate := time.Date(r.year, time.Month(r.month), day, 0, 0, 0, 0, time.UTC)

		if r.minBal < 0 {
			// Unchanged from before: the length of the below-£0 streak
			// containing this month's minimum.
			for _, s := range streaks {
				// Day-granularity means the streak's minimum and its recovery
				// can land on the same calendar date (multiple entries due the
				// same day) -- end must be an inclusive bound, not exclusive.
				if !minDate.Before(s.start) && !minDate.After(s.end) {
					fd.LowDays = int(s.end.Sub(s.start).Hours() / 24)
					fd.LowOngoing = s.ongoing
					break
				}
			}
		} else {
			// A low that never actually goes negative had no streak to
			// measure before -- instead, count days from the low point
			// until the next in-payment lifts it. Start just past the entry
			// that set the minimum (it dropped the balance, so it can't be
			// what lifts it back up); when the minimum is simply the
			// balance brought into the month (minDay == 0), search from the
			// month's very first entry instead.
			searchFrom := monthStart[i]
			if r.minDay > 0 {
				for j := monthStart[i]; j < monthStart[i+1]; j++ {
					if flat[j].date.Equal(minDate) && flat[j].balance == r.minBal {
						searchFrom = j + 1
						break
					}
				}
			}
			found := false
			for j := searchFrom; j < len(flat); j++ {
				if flat[j].itemType == "income" {
					fd.LowDays = int(flat[j].date.Sub(minDate).Hours() / 24)
					found = true
					break
				}
			}
			if !found {
				fd.LowOngoing = true
				if len(flat) > 0 {
					fd.LowDays = int(flat[len(flat)-1].date.Sub(minDate).Hours() / 24)
				}
			}
			// The low point is itself a real low day even when the in-payment
			// that lifts it lands the very same calendar date (a same-day
			// expense-then-income ordering, e.g.) -- floor at 1 rather than 0.
			if fd.LowDays < 1 {
				fd.LowDays = 1
			}
		}

		out = append(out, fd)
	}
	return out, nil
}

// ForecastRange computes consecutive period summaries from (fromYear,
// fromMonth) for `count` months, in one forward pass.
func ForecastRange(fromYear, fromMonth, count int) ([]ForecastSummary, error) {
	checkpoint, found, err := latestCheckpointAtOrBefore(fromYear, fromMonth)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("no balance checkpoint at or before this period -- add one via POST /checkpoints")
	}

	balance := checkpoint.Balance
	y, m := checkpoint.PeriodYear, checkpoint.PeriodMonth
	for y < fromYear || (y == fromYear && m < fromMonth) {
		var inc, exp, sav float64
		if y == checkpoint.PeriodYear && m == checkpoint.PeriodMonth {
			inc, exp, sav, err = periodNetFrom(y, m, checkpoint.PeriodDay)
		} else {
			inc, exp, sav, err = periodNet(y, m)
		}
		if err != nil {
			return nil, err
		}
		balance += inc - exp - sav
		y, m = nextPeriod(y, m)
	}

	out := make([]ForecastSummary, 0, count)
	for i := 0; i < count; i++ {
		inc, exp, sav, err := periodNet(y, m)
		if err != nil {
			return nil, err
		}
		cfInc, cfExp, cfSav := inc, exp, sav
		if y == checkpoint.PeriodYear && m == checkpoint.PeriodMonth {
			cfInc, cfExp, cfSav, err = periodNetFrom(y, m, checkpoint.PeriodDay)
			if err != nil {
				return nil, err
			}
		}
		carried := balance + cfInc - cfExp - cfSav
		out = append(out, ForecastSummary{
			PeriodYear: y, PeriodMonth: m,
			BroughtForward: balance, Income: inc, Expense: exp, Savings: sav,
			CarriedForward: carried,
		})
		balance = carried
		y, m = nextPeriod(y, m)
	}
	return out, nil
}
