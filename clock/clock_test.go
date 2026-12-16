package clock

import (
	"sync"
	"testing"
	"time"
)

func TestFakeStartsAtGivenTime(t *testing.T) {
	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	clk := NewFake(t0)

	if got := clk.Now(); !got.Equal(t0) {
		t.Fatalf("Now() = %v, want %v", got, t0)
	}
}

func TestFakeAdvance(t *testing.T) {
	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	clk := NewFake(t0)

	steps := []struct {
		name    string
		advance time.Duration
		want    time.Time
	}{
		{
			name:    "zero duration",
			advance: 0,
			want:    t0,
		},
		{
			name:    "one microsecond",
			advance: time.Microsecond,
			want:    t0.Add(time.Microsecond),
		},
		{
			name:    "one hour",
			advance: time.Hour,
			want:    t0.Add(time.Microsecond + time.Hour),
		},
	}

	for _, tc := range steps {
		t.Run(tc.name, func(t *testing.T) {
			clk.Advance(tc.advance)
			if got := clk.Now(); !got.Equal(tc.want) {
				t.Fatalf("Now() after Advance(%v) = %v, want %v", tc.advance, got, tc.want)
			}
		})
	}
}

func TestFakeAdvanceNegativePanics(t *testing.T) {
	clk := NewFake(time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC))

	defer func() {
		if r := recover(); r == nil {
			t.Fatal("Advance(-1) did not panic")
		}
	}()

	clk.Advance(-1)
}

func TestFakeSet(t *testing.T) {
	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(5 * time.Minute)
	clk := NewFake(t0)

	clk.Set(t1)
	if got := clk.Now(); !got.Equal(t1) {
		t.Fatalf("Now() after Set = %v, want %v", got, t1)
	}
}

func TestFakeConcurrentAccess(t *testing.T) {
	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	clk := NewFake(t0)

	const goroutines = 100
	var wg sync.WaitGroup
	wg.Add(goroutines)

	for range goroutines {
		go func() {
			defer wg.Done()
			clk.Advance(time.Microsecond)
			if got := clk.Now(); got.Before(t0) {
				t.Errorf("Now() = %v, before initial %v", got, t0)
			}
		}()
	}

	wg.Wait()

	want := t0.Add(goroutines * time.Microsecond)
	if got := clk.Now(); !got.Equal(want) {
		t.Fatalf("final Now() = %v, want %v", got, want)
	}
}

func TestRealIsMonotonicEnough(t *testing.T) {
	clk := Real()
	t1 := clk.Now()
	t2 := clk.Now()

	if t2.Before(t1) {
		t.Fatalf("Real().Now() went backwards: t1=%v, t2=%v", t1, t2)
	}
}
