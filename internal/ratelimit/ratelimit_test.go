package ratelimit

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func lim3(w Window) Limits { return Limits{w: Ptr(3)} }

func TestCheckAndReserveAndUsage(t *testing.T) {
	l := New()
	defer l.Stop()

	limits := Limits{RPM: Ptr(2), TPD: Ptr(100)}
	if r := l.CheckAndReserve("k1", "m", "slot-a", LevelModel, limits, Costs{Tokens: 60}); r != nil {
		t.Fatalf("unexpected rejection: %+v", r)
	}
	if got := l.Usage("k1", "m", "slot-a", LevelModel, RPM); got != 1 {
		t.Errorf("RPM usage = %d, want 1", got)
	}
	if got := l.Usage("k1", "m", "slot-a", LevelModel, TPD); got != 60 {
		t.Errorf("TPD usage = %d, want 60", got)
	}
	if got := l.Usage("k1", "m", "slot-b", LevelModel, RPM); got != 0 {
		t.Errorf("other slot usage = %d, want 0", got)
	}
}

func TestSlotCellsIndependent(t *testing.T) {
	l := New()
	defer l.Stop()

	limits := lim3(RPM)
	// Two slots sharing one model each charge their own cell.
	l.CheckAndReserve("k", "m", "a", LevelModel, limits, Costs{})
	l.CheckAndReserve("k", "m", "b", LevelModel, limits, Costs{})
	if got := l.Usage("k", "m", "a", LevelModel, RPM); got != 1 || l.Usage("k", "m", "b", LevelModel, RPM) != 1 {
		t.Fatalf("slot cells were not independent: %d/%d", l.Usage("k", "m", "a", LevelModel, RPM), l.Usage("k", "m", "b", LevelModel, RPM))
	}

	// Rejection on one slot does not object to the other.
	if r := l.CheckAndReserve("k", "m", "b", LevelModel, limits, Costs{}); r != nil {
		t.Fatalf("unexpected rejection on slot b: %+v", r)
	}
}

func TestRejectionRollsBackStagedWindows(t *testing.T) {
	l := New()
	defer l.Stop()

	limits := Limits{RPD: Ptr(1), TPM: Ptr(5)}
	if r := l.CheckAndReserve("k1", "m", "", LevelModel, limits, Costs{Tokens: 1}); r != nil {
		t.Fatalf("first reservation failed: %+v", r)
	}
	// Windows order runs TPM before RPD, so TPM commits and RPD rejects.
	r := l.CheckAndReserve("k1", "m", "", LevelModel, limits, Costs{Tokens: 1})
	if r == nil {
		t.Fatal("wanted a rejection")
	}
	if got := l.Usage("k1", "m", "", LevelModel, TPM); got != 1 {
		t.Errorf("staged TPM increment not rolled back: %d", got)
	}
}

func TestCharAndAudioWindows(t *testing.T) {
	l := New()
	defer l.Stop()

	limits := Limits{CPD: Ptr(10), ASEC: Ptr(30), AMIN: Ptr(1)}
	if r := l.CheckAndReserve("k", "tts", "s", LevelModel, limits, Costs{Chars: 8, AudioSec: 20}); r != nil {
		t.Fatalf("unexpected rejection: %+v", r)
	}
	// 8 chars consumed 8 of 10; two more reject.
	if r := l.CheckAndReserve("k", "tts", "s", LevelModel, limits, Costs{Chars: 3}); r == nil || r.Window != CPD {
		t.Errorf("want CPD rejection, got %+v", r)
	}
	// AMIN charges ceil(seconds/60): 20s -> 1 minute, at the cap.
	if got := l.Usage("k", "tts", "s", LevelModel, AMIN); got != 1 {
		t.Errorf("AMIN usage = %d, want 1", got)
	}
}

func TestRefundRestoresAllWindows(t *testing.T) {
	l := New()
	defer l.Stop()

	limits := Limits{RPM: Ptr(1), TPM: Ptr(10)}
	c := Costs{Tokens: 7}
	if r := l.CheckAndReserve("k", "m", "a", LevelModel, limits, c); r != nil {
		t.Fatal(r)
	}
	l.Refund("k", "m", "a", LevelModel, limits, c)
	for _, w := range []Window{RPM, TPM} {
		if got := l.Usage("k", "m", "a", LevelModel, w); got != 0 {
			t.Errorf("%s usage after refund = %d, want 0", w, got)
		}
	}
	if l.CheckAndReserve("k", "m", "a", LevelModel, limits, c) != nil {
		t.Error("refund did not release capacity")
	}
}

func TestReconcileAdjustsTokensOnly(t *testing.T) {
	l := New()
	defer l.Stop()

	limits := Limits{RPM: Ptr(1), TPM: Ptr(100)}
	l.CheckAndReserve("k", "m", "", LevelModel, limits, Costs{Tokens: 80})
	l.Reconcile("k", "m", "", LevelModel, 30, 80)
	if got := l.Usage("k", "m", "", LevelModel, TPM); got != 30 {
		t.Errorf("TPM after reconcile = %d, want 30", got)
	}
	if got := l.Usage("k", "m", "", LevelModel, RPM); got != 1 {
		t.Errorf("RPM changed by reconcile: %d", got)
	}
}

func TestMinuteRollover(t *testing.T) {
	l := New()
	defer l.Stop()
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return now }

	limits := Limits{RPM: Ptr(1)}
	if r := l.CheckAndReserve("k", "m", "", LevelModel, limits, Costs{}); r != nil {
		t.Fatal(r)
	}
	if r := l.CheckAndReserve("k", "m", "", LevelModel, limits, Costs{}); r == nil {
		t.Fatal("wanted a rejection in the same bucket")
	}
	now = now.Add(time.Minute)
	if r := l.CheckAndReserve("k", "m", "", LevelModel, limits, Costs{}); r != nil {
		t.Fatalf("bucket did not roll over: %+v", r)
	}
}

// Concurrent reservations must not overshoot a shared limit: every window's
// validation and commit run under the same lock.
func TestConcurrentReserve(t *testing.T) {
	l := New()
	defer l.Stop()

	limits := Limits{RPM: Ptr(50), TPM: Ptr(10)}
	const workers = 100
	var admitted, rejected atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r := l.CheckAndReserve("k", "m", "", LevelModel, limits, Costs{Tokens: 1}); r != nil {
				rejected.Add(1)
			} else {
				admitted.Add(1)
			}
		}()
	}
	wg.Wait()

	if got := admitted.Load(); got != 10 {
		t.Errorf("admitted = %d, want 10", got)
	}
	if got := rejected.Load(); got != workers-10 {
		t.Errorf("rejected = %d, want %d", got, workers-10)
	}
	if got := l.Usage("k", "m", "", LevelModel, RPM); got != 10 {
		t.Errorf("RPM usage = %d, want 10", got)
	}
	if got := l.Usage("k", "m", "", LevelModel, TPM); got != 10 {
		t.Errorf("TPM usage = %d, want 10", got)
	}
}

// Daily windows charge tokens (TPD) or characters (CPD) and refuse a charge
// that would cross the day's ceiling.
func TestDailyWindowsTPDAndCPD(t *testing.T) {
	cases := []struct {
		name        string
		limits      Limits
		first, next Costs
		window      Window
	}{
		{"tpd", Limits{TPD: Ptr(10)}, Costs{Tokens: 6}, Costs{Tokens: 5}, TPD},
		{"cpd", Limits{CPD: Ptr(10)}, Costs{Chars: 6}, Costs{Chars: 5}, CPD},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := New()
			defer l.Stop()
			if r := l.CheckAndReserve("k", "m", "", LevelModel, tc.limits, tc.first); r != nil {
				t.Fatalf("first reservation: %+v", r)
			}
			if got := l.Usage("k", "m", "", LevelModel, tc.window); got != 6 {
				t.Errorf("%s usage = %d, want 6", tc.window, got)
			}
			if r := l.CheckAndReserve("k", "m", "", LevelModel, tc.limits, tc.next); r == nil || r.Window != tc.window {
				t.Errorf("want %s rejection, got %+v", tc.window, r)
			}
			if got := l.Usage("k", "m", "", LevelModel, tc.window); got != 6 {
				t.Errorf("%s usage after rejection = %d, want 6 (no overshoot)", tc.window, got)
			}
		})
	}
}

// Audio seconds charge ASEC directly and AMIN in whole minutes.
func TestAudioWindows(t *testing.T) {
	cases := []struct {
		name        string
		limits      Limits
		first, next Costs
		window      Window
		usage       int64
	}{
		{"asec", Limits{ASEC: Ptr(60)}, Costs{AudioSec: 45}, Costs{AudioSec: 20}, ASEC, 45},
		{"amin", Limits{AMIN: Ptr(2)}, Costs{AudioSec: 61}, Costs{AudioSec: 1}, AMIN, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := New()
			defer l.Stop()
			if r := l.CheckAndReserve("k", "m", "", LevelModel, tc.limits, tc.first); r != nil {
				t.Fatalf("first reservation: %+v", r)
			}
			if got := l.Usage("k", "m", "", LevelModel, tc.window); got != tc.usage {
				t.Errorf("%s usage = %d, want %d", tc.window, got, tc.usage)
			}
			if r := l.CheckAndReserve("k", "m", "", LevelModel, tc.limits, tc.next); r == nil || r.Window != tc.window {
				t.Errorf("want %s rejection, got %+v", tc.window, r)
			}
		})
	}
}

// When the provider reports more tokens than reserved, reconcile credits the
// difference to both token windows without touching the request counter.
func TestReconcileAboveEstimate(t *testing.T) {
	l := New()
	defer l.Stop()

	limits := Limits{RPM: Ptr(1), TPM: Ptr(100), TPD: Ptr(1000)}
	if r := l.CheckAndReserve("k", "m", "", LevelModel, limits, Costs{Tokens: 20}); r != nil {
		t.Fatal(r)
	}
	l.Reconcile("k", "m", "", LevelModel, 70, 20)
	for _, w := range []Window{TPM, TPD} {
		if got := l.Usage("k", "m", "", LevelModel, w); got != 70 {
			t.Errorf("%s after reconcile = %d, want 70", w, got)
		}
	}
	if got := l.Usage("k", "m", "", LevelModel, RPM); got != 1 {
		t.Errorf("RPM changed by reconcile: %d", got)
	}
}

// A call that never reached upstream refunds every charged window, restoring
// the full reservation and never driving a counter below zero.
func TestRefundAfterFailure(t *testing.T) {
	l := New()
	defer l.Stop()

	limits := Limits{RPM: Ptr(1), TPM: Ptr(50), TPD: Ptr(100)}
	c := Costs{Tokens: 30}
	if r := l.CheckAndReserve("k", "m", "", LevelModel, limits, c); r != nil {
		t.Fatal(r)
	}
	l.Refund("k", "m", "", LevelModel, limits, c)
	for _, w := range []Window{RPM, TPM, TPD} {
		if got := l.Usage("k", "m", "", LevelModel, w); got != 0 {
			t.Errorf("%s after refund = %d, want 0", w, got)
		}
	}
	// A second refund must not push any counter negative.
	l.Refund("k", "m", "", LevelModel, limits, c)
	if got := l.Usage("k", "m", "", LevelModel, TPM); got != 0 {
		t.Errorf("TPM after double refund = %d, want 0", got)
	}
	if r := l.CheckAndReserve("k", "m", "", LevelModel, limits, c); r != nil {
		t.Errorf("refund did not release capacity: %+v", r)
	}
}

// A minute boundary resets TPM but not TPD; the daily window still refuses a
// second request and only clears once the UTC day rolls over.
func TestMinuteRolloverKeepsDailyWindow(t *testing.T) {
	l := New()
	defer l.Stop()
	now := time.Date(2026, 6, 1, 10, 0, 30, 0, time.UTC)
	l.now = func() time.Time { return now }

	limits := Limits{TPM: Ptr(1), TPD: Ptr(1)}
	c := Costs{Tokens: 1}
	if r := l.CheckAndReserve("k", "m", "", LevelModel, limits, c); r != nil {
		t.Fatal(r)
	}
	if r := l.CheckAndReserve("k", "m", "", LevelModel, limits, c); r == nil || r.Window != TPM {
		t.Fatalf("want TPM rejection in the same minute, got %+v", r)
	}

	now = now.Add(time.Minute)
	if r := l.CheckAndReserve("k", "m", "", LevelModel, limits, c); r == nil || r.Window != TPD {
		t.Fatalf("want TPD rejection after TPM rolled over, got %+v", r)
	}

	now = now.AddDate(0, 0, 1)
	if r := l.CheckAndReserve("k", "m", "", LevelModel, limits, c); r != nil {
		t.Fatalf("daily bucket did not roll over: %+v", r)
	}
}
