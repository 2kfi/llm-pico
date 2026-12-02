package usage

import (
	"math"
	"testing"
)

func fptr(v float64) *float64 { return &v }

func checkCost(t *testing.T, got, want *float64) {
	t.Helper()
	if want == nil {
		if got != nil {
			t.Errorf("cost = %v, want nil", *got)
		}
		return
	}
	if got == nil {
		t.Fatalf("cost = nil, want %v", *want)
	}
	if math.Abs(*got-*want) > 1e-9 {
		t.Errorf("cost = %v, want %v", *got, *want)
	}
}

func TestCostNilRates(t *testing.T) {
	checkCost(t, Cost(1000, 500, nil, nil), nil)
	checkCost(t, Cost(0, 0, nil, nil), nil)
}

func TestCost(t *testing.T) {
	tests := []struct {
		name    string
		prompt  int
		compl   int
		inRate  *float64
		outRate *float64
		want    *float64
	}{
		{"input only", 1_000_000, 1_000_000, fptr(10), nil, fptr(10)},
		{"output only", 1_000_000, 1_000_000, nil, fptr(20), fptr(20)},
		{"both rates", 1_000_000, 500_000, fptr(10), fptr(20), fptr(20)},
		{"zero tokens", 0, 0, fptr(10), fptr(20), fptr(0)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checkCost(t, Cost(tt.prompt, tt.compl, tt.inRate, tt.outRate), tt.want)
		})
	}
}

func TestCostCachedClamping(t *testing.T) {
	tests := []struct {
		name   string
		prompt int
		cached int
		want   *float64
	}{
		{"cached exceeds prompt", 100, 500, fptr(100.0 / 1e6 * 1)},
		{"negative cached", 100, -50, fptr(100.0 / 1e6 * 10)},
		{"cached equals prompt", 100, 100, fptr(100.0 / 1e6 * 1)},
		{"cached within prompt", 100, 40, fptr(60.0/1e6*10 + 40.0/1e6*1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checkCost(t, CostCached(tt.prompt, tt.cached, 0, fptr(10), nil, fptr(1)), tt.want)
		})
	}
}

func TestCostCachedRateFallback(t *testing.T) {
	// prompt=1000, cached=400, completion=100, in=10, out=20
	// uncached 600 * 10 + cached 400 * rate + output 100 * 20, all /1e6.
	tests := []struct {
		name string
		rate *float64
		want *float64
	}{
		{"explicit cached rate", fptr(1), fptr(0.006 + 0.0004 + 0.002)},
		{"nil falls back to input rate", nil, fptr(0.006 + 0.004 + 0.002)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checkCost(t, CostCached(1000, 400, 100, fptr(10), fptr(20), tt.rate), tt.want)
		})
	}
}

func TestCostCachedNilRates(t *testing.T) {
	checkCost(t, CostCached(1000, 400, 100, nil, nil, nil), nil)
	// A cached-only rate still produces a number, even with no input/output rates.
	checkCost(t, CostCached(1000, 400, 100, nil, nil, fptr(1)), fptr(400.0/1e6*1))
}

func TestClassifyStatuses(t *testing.T) {
	tests := []struct {
		status int
		want   string
	}{
		{429, ErrRateLimited},
		{401, ErrInvalidKey},
		{402, ErrQuotaExceeded},
		{503, ErrOverloaded},
		{504, ErrTimeout},
		{500, ErrUpstream},
		{502, ErrUpstream},
		{400, ErrUnknown},
		{200, ErrUnknown},
	}
	for _, tt := range tests {
		if got := Classify(tt.status, ""); got != tt.want {
			t.Errorf("Classify(%d) = %q, want %q", tt.status, got, tt.want)
		}
	}
}

func TestClassifyContentFilterBody(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"plain", 200, "finish_reason: content_filter", ErrContentFilter},
		{"mixed case", 200, "CONTENT_FILTER detected", ErrContentFilter},
		{"precedes upstream", 500, `{"error":"content_filter"}`, ErrContentFilter},
		{"specific status wins", 429, "content_filter", ErrRateLimited},
		{"no match", 200, "all fine", ErrUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Classify(tt.status, tt.body); got != tt.want {
				t.Errorf("Classify(%d, %q) = %q, want %q", tt.status, tt.body, got, tt.want)
			}
		})
	}
}

func TestRetryable(t *testing.T) {
	tests := []struct {
		status int
		want   bool
	}{
		{200, false},
		{400, false},
		{401, false},
		{429, true},
		{500, true},
		{503, true},
		{504, true},
	}
	for _, tt := range tests {
		if got := Retryable(tt.status); got != tt.want {
			t.Errorf("Retryable(%d) = %v, want %v", tt.status, got, tt.want)
		}
	}
}
