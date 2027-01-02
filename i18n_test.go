package goserver

import (
	"math"
	"strconv"
	"testing"
)

func TestFormatShortCount(t *testing.T) {
	i := &I18n{}
	minWant, maxWant := "-2.1B", "2.1B"
	if strconv.IntSize == 64 {
		minWant, maxWant = "-9223372T", "9223372T"
	}
	for _, tt := range []struct {
		count int
		lang  string
		want  string
	}{
		{-999, "en", "-999"},
		{1_000, "en", "1K"},
		{-1_260, "de", "-1,3K"},
		{1_000_000, "en", "1M"},
		{1_000_000_000, "en", "1B"},
		{math.MinInt, "en", minWant},
		{math.MaxInt, "en", maxWant},
	} {
		if got := i.FormatShortCount(tt.count, tt.lang); got != tt.want {
			t.Errorf("FormatShortCount(%d, %q) = %q, want %q", tt.count, tt.lang, got, tt.want)
		}
	}
}

func TestCountMagnitudeAtMinInt(t *testing.T) {
	want := uint64(math.MaxInt) + 1
	if got := countMagnitude(math.MinInt); got != want {
		t.Errorf("countMagnitude(MinInt) = %d, want %d", got, want)
	}
}
