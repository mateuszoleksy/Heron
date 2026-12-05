package tui

import (
	"fmt"
	"time"

	heronv1 "github.com/mateuszoleksy/heron/gen/heron/v1"
)

type Level int

const (
	LevelOK Level = iota
	LevelWarn
	LevelBad
)

const (
	healthWindow = 10 // ticks (~seconds) that health is judged over
	minSegs      = 20 // below this a retransmit ratio is noise
)

// Health is a judgement of one conversation over the recent window.
type Health struct {
	Level      Level
	RetransPct float64 // -1 when there's too little traffic to tell
	Retrans    uint32
	Segs       uint32
	Resets     uint32
	Refused    uint32
	Timeouts   uint32
	Connects   uint32
	ConnAvg    time.Duration
	Score      float64 // for sorting problems, higher = worse
	Reasons    []string
}

func (h *Health) raise(l Level, reason string) {
	if l > h.Level {
		h.Level = l
	}
	h.Reasons = append(h.Reasons, reason)
}

// assess judges a window of samples. External peers get looser latency limits
// since internet RTTs are naturally higher than in-cluster ones.
func assess(w sample, srttUs uint32, peer heronv1.EndpointKind) Health {
	h := Health{
		RetransPct: -1,
		Retrans:    w.retrans,
		Segs:       w.segs,
		Resets:     w.rstSent + w.rstRecv,
		Refused:    w.refused,
		Timeouts:   w.timeouts,
		Connects:   w.connects,
	}
	if w.connects > 0 {
		h.ConnAvg = time.Duration(w.connNs / uint64(w.connects))
	}
	external := peer == heronv1.EndpointKind_ENDPOINT_KIND_EXTERNAL

	if w.segs >= minSegs {
		h.RetransPct = float64(w.retrans) / float64(w.segs) * 100
		switch {
		case h.RetransPct >= 5:
			h.raise(LevelBad, fmt.Sprintf("retrans %s", humanPct(h.RetransPct)))
		case h.RetransPct >= 1:
			h.raise(LevelWarn, fmt.Sprintf("retrans %s", humanPct(h.RetransPct)))
		}
	}
	if w.refused > 0 {
		h.raise(LevelBad, fmt.Sprintf("%d refused", w.refused))
	}
	if w.timeouts > 0 {
		h.raise(LevelBad, fmt.Sprintf("%d connect timeouts", w.timeouts))
	}
	// Refused connects are RSTs too; don't report them twice.
	if other := h.Resets - min(h.Resets, w.refused); other > 0 {
		h.raise(LevelWarn, fmt.Sprintf("%d resets", other))
	}

	if w.dnsFail > 0 {
		h.raise(LevelBad, fmt.Sprintf("%d dns failures", w.dnsFail))
	}
	if w.dnsTimeouts > 0 {
		h.raise(LevelBad, fmt.Sprintf("%d dns timeouts", w.dnsTimeouts))
	}
	if w.dnsNX > 0 {
		h.raise(LevelWarn, fmt.Sprintf("%d NXDOMAIN", w.dnsNX))
	}

	rtt := time.Duration(srttUs) * time.Microsecond
	rttLimit, connLimit := 50*time.Millisecond, 200*time.Millisecond
	if external {
		rttLimit, connLimit = 300*time.Millisecond, time.Second
	}
	if rtt > rttLimit {
		h.raise(LevelWarn, "rtt "+humanDur(rtt))
	}
	if h.ConnAvg > connLimit {
		h.raise(LevelWarn, "connect "+humanDur(h.ConnAvg))
	}

	h.Score = float64(h.Level) * 100
	if h.RetransPct > 0 {
		h.Score += h.RetransPct * 10
	}
	h.Score += float64(w.refused+w.timeouts)*25 + float64(h.Resets)*2 + float64(rtt.Milliseconds())/10
	h.Score += float64(w.dnsFail+w.dnsTimeouts)*25 + float64(w.dnsNX)*5
	return h
}
