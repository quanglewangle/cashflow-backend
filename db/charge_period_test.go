package db

import (
	"testing"
	"time"
)

func TestChargeVsCheckpointPaymentPeriod(t *testing.T) {
	// Visacard: statement on the 14th, paid on the 9th of the following month.
	visa := CreditCard{StatementDay: 14, PaymentDueDay: 9, PaymentDueMonthOffset: 1}
	day := func(m time.Month, d int) time.Time { return time.Date(2026, m, d, 0, 0, 0, 0, time.UTC) }

	cases := []struct {
		name         string
		fn           func(CreditCard, time.Time) (int, int)
		date         time.Time
		wantY, wantM int
	}{
		{"charge before statement day", paymentPeriodFor, day(12, 13), 2027, 1},
		{"charge on statement day is pending, next statement", paymentPeriodFor, day(12, 14), 2027, 2},
		{"charge after statement day", paymentPeriodFor, day(12, 15), 2027, 2},
		{"checkpoint on statement day is that statement", checkpointPaymentPeriod, day(12, 14), 2027, 1},
		{"checkpoint after statement day", checkpointPaymentPeriod, day(12, 15), 2027, 2},
	}
	for _, c := range cases {
		y, m := c.fn(visa, c.date)
		if y != c.wantY || m != c.wantM {
			t.Errorf("%s: got %d-%02d, want %d-%02d", c.name, y, m, c.wantY, c.wantM)
		}
	}
}

func TestCardTaggedExtraDateOneOff(t *testing.T) {
	day := 14
	oneOff := Entry{PeriodYear: 2026, PeriodMonth: 12, DueDay: &day}
	got, ok := cardTaggedExtraDate(oneOff)
	if !ok || !got.Equal(time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("dated one-off: got %v %v", got, ok)
	}
	if _, ok := cardTaggedExtraDate(Entry{PeriodYear: 2026, PeriodMonth: 12}); ok {
		t.Errorf("undated buffer should have no date")
	}
}
