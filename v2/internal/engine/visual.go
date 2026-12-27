package engine

import (
	"math/bits"

	"squeezarr/v2/internal/media"
)

const pairBytes = thumbWidth * thumbHeight * 2

// Four time-aligned pairs per second. Require sustained disagreement with
// bright or moving reference content, never just dark or repeated output.
type visualCheck struct {
	current, previous [pairBytes]byte
	used, frames      int
	black, still      int
	motion            uint8
	frozen            bool
	longestBlack      int
}

func (v *visualCheck) Write(data []byte) (int, error) {
	n := len(data)
	for len(data) > 0 {
		k := copy(v.current[v.used:], data)
		data = data[k:]
		v.used += k
		if v.used == pairBytes {
			v.observe()
			v.previous = v.current
			v.used = 0
		}
	}
	return n, nil
}

func (v *visualCheck) observe() {
	var refBright, outBright, refChange, outChange, changedPixels int
	const pixels = pairBytes / 2
	for i, b := range v.current {
		delta := int(b) - int(v.previous[i])
		if delta < 0 {
			delta = -delta
		}
		if i%(2*thumbWidth) < thumbWidth {
			refChange += delta
			if delta > 32 {
				changedPixels++
			}
			if b > 48 {
				refBright++
			}
		} else {
			outChange += delta
			if b > 10 {
				outBright++
			}
		}
	}
	if refBright > pixels/10 && outBright < pixels/100 {
		v.black++
	} else {
		v.black = 0
	}
	// Ignore a single scene cut or a static title. Changes confined to a
	// moving region count even if the rest of the picture is stationary.
	v.motion <<= 1
	if v.frames > 0 && outChange < pixels/4 {
		v.still++
		if refChange > pixels*3 || changedPixels > pixels/50 {
			v.motion |= 1
		}
		if v.still >= 2*thumbRate && bits.OnesCount8(v.motion) >= 6 {
			v.frozen = true
		}
	} else {
		v.still = 0
		v.motion = 0
	}
	v.longestBlack = max(v.longestBlack, v.black)
	v.frames++
}

func (v *visualCheck) result() error {
	if v.longestBlack >= min(v.frames, thumbRate) {
		return media.RejectReason("unexpected_black")
	}
	if v.frozen {
		return media.RejectReason("unexpected_freeze")
	}
	return nil
}
