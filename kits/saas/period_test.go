package saas

import (
	"testing"
	"time"
)

func TestAddPeriodsClampsDay(t *testing.T) {
	ms := func(y int, m time.Month, d int) int64 { return time.Date(y, m, d, 8, 30, 0, 0, time.UTC).UnixMilli() }
	for _, c := range []struct {
		anchor int64
		period string
		n      int64
		want   int64
	}{
		{ms(2026, 1, 31), "month", 1, ms(2026, 2, 28)},
		{ms(2026, 1, 31), "month", 2, ms(2026, 3, 31)},
		{ms(2028, 1, 31), "month", 1, ms(2028, 2, 29)},
		{ms(2026, 11, 30), "month", 3, ms(2027, 2, 28)},
		{ms(2028, 2, 29), "year", 1, ms(2029, 2, 28)},
		{ms(2028, 2, 29), "year", 4, ms(2032, 2, 29)},
		{ms(2026, 12, 15), "month", 1, ms(2027, 1, 15)},
	} {
		if got := addPeriods(c.anchor, c.period, c.n); got != c.want {
			t.Errorf("%v +%d %s = %v, want %v", time.UnixMilli(c.anchor).UTC(), c.n, c.period, time.UnixMilli(got).UTC(), time.UnixMilli(c.want).UTC())
		}
	}
}
