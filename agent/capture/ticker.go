package capture

import "time"

// ticker wraps time.Ticker behind a tiny interface so tests can drive the
// capture loop deterministically.
type ticker struct{ t *time.Ticker }

func newTicker(fps int) *ticker { return &ticker{t: time.NewTicker(time.Second / time.Duration(fps))} }

func (t *ticker) C() <-chan time.Time { return t.t.C }
func (t *ticker) Stop()               { t.t.Stop() }
