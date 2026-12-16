package ratelimit

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestLimitValidate(t *testing.T) {
	tests := []struct {
		name    string
		limit   Limit
		wantErr bool
	}{
		{
			name:  "valid token bucket",
			limit: Limit{Algorithm: TokenBucket, Rate: 10, Period: time.Second, Burst: 20},
		},
		{
			name:  "valid token bucket zero burst",
			limit: Limit{Algorithm: TokenBucket, Rate: 10, Period: time.Second},
		},
		{
			name:  "valid gcra",
			limit: Limit{Algorithm: GCRA, Rate: 100, Period: time.Minute, Burst: 5},
		},
		{
			name:  "valid sliding window burst zero",
			limit: Limit{Algorithm: SlidingWindow, Rate: 100, Period: time.Minute},
		},
		{
			name:  "valid sliding window burst equals rate",
			limit: Limit{Algorithm: SlidingWindow, Rate: 100, Period: time.Minute, Burst: 100},
		},
		{
			name:  "valid max period",
			limit: Limit{Algorithm: GCRA, Rate: 100, Period: MaxPeriod, Burst: 10},
		},
		{
			name:    "rate zero",
			limit:   Limit{Algorithm: TokenBucket, Rate: 0, Period: time.Second},
			wantErr: true,
		},
		{
			name:    "rate negative",
			limit:   Limit{Algorithm: GCRA, Rate: -5, Period: time.Second},
			wantErr: true,
		},
		{
			name:    "period below 1ms",
			limit:   Limit{Algorithm: TokenBucket, Rate: 10, Period: 500 * time.Microsecond},
			wantErr: true,
		},
		{
			name:    "period exceeds max",
			limit:   Limit{Algorithm: TokenBucket, Rate: 10, Period: MaxPeriod + time.Millisecond},
			wantErr: true,
		},
		{
			name:    "burst negative",
			limit:   Limit{Algorithm: TokenBucket, Rate: 10, Period: time.Second, Burst: -1},
			wantErr: true,
		},
		{
			name:    "unknown algorithm",
			limit:   Limit{Algorithm: "fixed_window", Rate: 10, Period: time.Second},
			wantErr: true,
		},
		{
			name:    "sliding window burst differs from rate",
			limit:   Limit{Algorithm: SlidingWindow, Rate: 10, Period: time.Second, Burst: 5},
			wantErr: true,
		},
		{
			name:    "sliding window rate exceeds max",
			limit:   Limit{Algorithm: SlidingWindow, Rate: MaxSlidingWindowRate + 1, Period: time.Second},
			wantErr: true,
		},
		{
			name:  "valid max period burst 142",
			limit: Limit{Algorithm: GCRA, Rate: 1, Period: MaxPeriod, Burst: 142},
		},
		{
			name:  "valid gcra rate equals period microseconds",
			limit: Limit{Algorithm: GCRA, Rate: 1000, Period: time.Millisecond, Burst: 10},
		},
		{
			name:  "valid token bucket rate exceeds period microseconds",
			limit: Limit{Algorithm: TokenBucket, Rate: 10_000, Period: time.Millisecond, Burst: 10},
		},
		{
			name:    "gcra rate exceeds period microseconds",
			limit:   Limit{Algorithm: GCRA, Rate: 1_000_000, Period: time.Millisecond},
			wantErr: true,
		},
		{
			name:    "overflowing burst and interval",
			limit:   Limit{Algorithm: GCRA, Rate: 1, Period: MaxPeriod, Burst: 1_000_000},
			wantErr: true,
		},
		{
			name:    "gcra max period burst 300 overflows duration",
			limit:   Limit{Algorithm: GCRA, Rate: 1, Period: MaxPeriod, Burst: 300},
			wantErr: true,
		},
		{
			name:    "token bucket huge burst breaks float precision",
			limit:   Limit{Algorithm: TokenBucket, Rate: 1_000_000_000, Period: time.Millisecond, Burst: 1 << 60},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.limit.Validate()
			if tc.wantErr {
				if !errors.Is(err, ErrInvalidLimit) {
					t.Fatalf("Validate() error = %v, want errors.Is(ErrInvalidLimit)", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Validate() unexpected error: %v", err)
			}
		})
	}
}

func TestEffectiveBurst(t *testing.T) {
	tests := []struct {
		name  string
		limit Limit
		want  int64
	}{
		{
			name:  "burst zero defaults to rate",
			limit: Limit{Rate: 10, Burst: 0},
			want:  10,
		},
		{
			name:  "explicit burst",
			limit: Limit{Rate: 10, Burst: 5},
			want:  5,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.limit.EffectiveBurst(); got != tc.want {
				t.Fatalf("EffectiveBurst() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestCapacity(t *testing.T) {
	tests := []struct {
		name  string
		limit Limit
		want  int64
	}{
		{
			name:  "token bucket uses burst",
			limit: Limit{Algorithm: TokenBucket, Rate: 10, Burst: 25},
			want:  25,
		},
		{
			name:  "gcra uses burst",
			limit: Limit{Algorithm: GCRA, Rate: 10, Burst: 3},
			want:  3,
		},
		{
			name:  "sliding window uses rate",
			limit: Limit{Algorithm: SlidingWindow, Rate: 10, Burst: 0},
			want:  10,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.limit.Capacity(); got != tc.want {
				t.Fatalf("Capacity() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestEmissionInterval(t *testing.T) {
	tests := []struct {
		name  string
		limit Limit
		want  int64
	}{
		{
			name:  "100 per 1m",
			limit: Limit{Rate: 100, Period: time.Minute},
			want:  600_000,
		},
		{
			name:  "3 per 1s",
			limit: Limit{Rate: 3, Period: time.Second},
			want:  333_334,
		},
		{
			name:  "1000 per 1ms minimum",
			limit: Limit{Rate: 1000, Period: time.Millisecond},
			want:  1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.limit.EmissionInterval(); got != tc.want {
				t.Fatalf("EmissionInterval() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestValidateCost(t *testing.T) {
	tb := Limit{Algorithm: TokenBucket, Rate: 10, Period: time.Second, Burst: 5}
	tests := []struct {
		name    string
		lim     Limit
		cost    int64
		wantErr bool
	}{
		{name: "sliding window capacity is Rate", lim: Limit{Algorithm: SlidingWindow, Rate: 10, Period: time.Second}, cost: 10},
		{name: "sliding window above Rate", lim: Limit{Algorithm: SlidingWindow, Rate: 10, Period: time.Second}, cost: 11, wantErr: true},
		{name: "zero", lim: tb, cost: 0, wantErr: true},
		{name: "negative", lim: tb, cost: -1, wantErr: true},
		{name: "above capacity", lim: tb, cost: 6, wantErr: true},
		{name: "min valid", lim: tb, cost: 1, wantErr: false},
		{name: "max valid", lim: tb, cost: 5, wantErr: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.lim.ValidateCost(tc.cost)
			if tc.wantErr {
				if !errors.Is(err, ErrInvalidCost) {
					t.Fatalf("ValidateCost(%d) error = %v, want ErrInvalidCost", tc.cost, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidateCost(%d) unexpected error: %v", tc.cost, err)
			}
		})
	}
}

func TestValidateKey(t *testing.T) {
	tests := []struct {
		name    string
		key     string
		wantErr bool
	}{
		{name: "empty", key: "", wantErr: true},
		{name: "257 bytes", key: strings.Repeat("a", MaxKeyLen+1), wantErr: true},
		{name: "1 byte", key: "a", wantErr: false},
		{name: "256 bytes", key: strings.Repeat("a", MaxKeyLen), wantErr: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateKey(tc.key)
			if tc.wantErr {
				if !errors.Is(err, ErrInvalidKey) {
					t.Fatalf("ValidateKey() error = %v, want ErrInvalidKey", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidateKey() unexpected error: %v", err)
			}
		})
	}
}

func TestParseAlgorithm(t *testing.T) {
	for _, alg := range []Algorithm{TokenBucket, GCRA, SlidingWindow} {
		got, err := ParseAlgorithm(string(alg))
		if err != nil {
			t.Fatalf("ParseAlgorithm(%q) unexpected error: %v", alg, err)
		}
		if got != alg {
			t.Fatalf("ParseAlgorithm(%q) = %q, want %q", alg, got, alg)
		}
	}

	if _, err := ParseAlgorithm("fixed_window"); !errors.Is(err, ErrInvalidLimit) {
		t.Fatalf("ParseAlgorithm(\"fixed_window\") error = %v, want ErrInvalidLimit", err)
	}
}

func TestLimitHash(t *testing.T) {
	a := Limit{Algorithm: GCRA, Rate: 10, Period: time.Second}
	b := a
	b.Burst = 10 // same effective burst as Burst 0
	if LimitHash(a) != LimitHash(b) {
		t.Fatal("Burst 0 and Burst == Rate must hash identically")
	}
	b.Burst = 11
	if LimitHash(a) == LimitHash(b) {
		t.Fatal("different effective burst must hash differently")
	}
	c := a
	c.Period = 2 * time.Second
	if LimitHash(a) == LimitHash(c) {
		t.Fatal("different period must hash differently")
	}
}
