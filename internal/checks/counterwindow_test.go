package checks

import (
	"testing"
	"time"
)

func TestCounterWindowAdvance(t *testing.T) {
	t0 := time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC)
	type step struct {
		after      time.Duration
		count      int
		wantGrowth int
		wantSpan   time.Duration
	}
	cases := []struct {
		name   string
		window time.Duration
		steps  []step
	}{
		{
			// The default 30s engine tick lands a few ms past a 30s window: the
			// previous sample must stay the baseline, or growth is +0 forever.
			name:   "window no longer than the sampling interval",
			window: 30 * time.Second,
			steps: []step{
				{0, 10, 0, 0},
				{30*time.Second + 5*time.Millisecond, 15, 5, 30*time.Second + 5*time.Millisecond},
				{60*time.Second + 9*time.Millisecond, 22, 7, 30*time.Second + 4*time.Millisecond},
			},
		},
		{
			name:   "window longer than the interval baselines on the oldest sample inside it",
			window: 30 * time.Second,
			steps: []step{
				{0, 1, 0, 0},
				{10 * time.Second, 2, 1, 10 * time.Second},
				{20 * time.Second, 3, 2, 20 * time.Second},
				{40 * time.Second, 9, 7, 30 * time.Second},
			},
		},
		{
			// A tick a few ms late must not drop the sample taken exactly one
			// window ago, or growth covers one interval less than within.
			name:   "jitter keeps the sample at the window start as the baseline",
			window: 60 * time.Second,
			steps: []step{
				{0, 1, 0, 0},
				{30*time.Second + 3*time.Millisecond, 2, 1, 30*time.Second + 3*time.Millisecond},
				{60*time.Second + 6*time.Millisecond, 4, 3, 60*time.Second + 6*time.Millisecond},
				{90*time.Second + 9*time.Millisecond, 7, 5, 60*time.Second + 6*time.Millisecond},
			},
		},
		{
			// After a gap the stale sample is the only one before the window
			// start; once a sample lands nearer to it, the stale one goes.
			name:   "the baseline is the sample nearest to the window start",
			window: 60 * time.Second,
			steps: []step{
				{0, 1, 0, 0},
				{30 * time.Second, 2, 1, 30 * time.Second},
				{5 * time.Minute, 6, 4, 270 * time.Second},
				{5*time.Minute + 30*time.Second, 8, 2, 30 * time.Second},
				{6 * time.Minute, 9, 3, 60 * time.Second},
			},
		},
		{
			// Equidistant samples resolve to the one inside the window, so a
			// window close to the interval never measures over 1.5 intervals.
			name:   "a tie keeps the sample inside the window",
			window: 60 * time.Second,
			steps: []step{
				{0, 1, 0, 0},
				{40 * time.Second, 2, 1, 40 * time.Second},
				{80 * time.Second, 3, 1, 40 * time.Second},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := &counterWindow{}
			for i, s := range tc.steps {
				growth, span := w.advance(t0.Add(s.after), s.count, tc.window)
				if growth != s.wantGrowth || span != s.wantSpan {
					t.Fatalf("step %d: growth, span = %d, %v; want %d, %v", i, growth, span, s.wantGrowth, s.wantSpan)
				}
			}
		})
	}
}
