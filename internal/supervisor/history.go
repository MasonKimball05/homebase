package supervisor

import "time"

// history keeps how long an app's health checks took, averaged over 5-minute
// stretches for the last 12 hours, so the dashboard can show an app getting
// slower. It lives in memory: a restart of homebase starts it afresh.
type history struct {
	slots []slot // oldest first; stretches with no checks are simply missing
}

type slot struct {
	start  time.Time
	sumMs  int64
	passed int64
}

const (
	slotLength   = 5 * time.Minute
	historySlots = 144
)

func (h *history) add(now time.Time, c Health) {
	start := now.Truncate(slotLength)
	if n := len(h.slots); n == 0 || h.slots[n-1].start.Before(start) {
		h.slots = append(h.slots, slot{start: start})
		if len(h.slots) > historySlots {
			h.slots = append(h.slots[:0], h.slots[1:]...)
		}
	}
	if c.OK {
		s := &h.slots[len(h.slots)-1]
		s.sumMs += c.LatencyMs
		s.passed++
	}
}

// values is one number per stretch from the first one known until now: the
// average, or -1 for a stretch where no check passed.
func (h *history) values(now time.Time) []int64 {
	if len(h.slots) == 0 {
		return nil
	}
	var out []int64
	i := 0
	first := h.slots[0].start
	if oldest := now.Truncate(slotLength).Add(-(historySlots - 1) * slotLength); first.Before(oldest) {
		first = oldest
	}
	for t := first; !t.After(now); t = t.Add(slotLength) {
		for i < len(h.slots) && h.slots[i].start.Before(t) {
			i++
		}
		v := int64(-1)
		if i < len(h.slots) && h.slots[i].start.Equal(t) && h.slots[i].passed > 0 {
			v = h.slots[i].sumMs / h.slots[i].passed
		}
		out = append(out, v)
	}
	return out
}
