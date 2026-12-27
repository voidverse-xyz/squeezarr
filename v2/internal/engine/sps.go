package engine

type hevcGeometry struct {
	width, height            int
	left, right, top, bottom int
	chroma, depth            int
}

// HEVC SPS syntax through bit_depth_chroma_minus8. The decoder checks
// the stream separately. Compare the actual coded surfaces and
// crop rectangles, not just the two derived display sizes.
func parseSPS(nal []byte) (hevcGeometry, int, bool) {
	var g hevcGeometry
	if len(nal) < 3 || nal[0] != 33<<1 || nal[1] != 1 {
		return g, 0, false
	}
	payload := nal[2:]
	raw := make([]byte, 0, len(payload))
	zeros := 0
	for i, v := range payload {
		if zeros == 2 && v == 3 {
			if i+1 == len(payload) || payload[i+1] > 3 {
				return g, 0, false
			}
			zeros = 0
			continue
		}
		if v == 0 {
			zeros++
		} else {
			zeros = 0
		}
		raw = append(raw, v)
	}
	b := spsBits{data: raw}
	b.skip(4)
	layers := b.read(3)
	if layers > 6 {
		return g, 0, false
	}
	b.skip(1 + 96)
	var flags [6]int
	for i := 0; i < layers; i++ {
		flags[i] = b.read(2)
	}
	if layers > 0 {
		b.skip((8 - layers) * 2)
	}
	for _, f := range flags {
		if f&2 != 0 {
			b.skip(88)
		}
		if f&1 != 0 {
			b.skip(8)
		}
	}
	id := b.ue()
	if id > 15 {
		return g, 0, false
	}
	g.chroma = b.ue()
	if g.chroma > 3 {
		return g, 0, false
	}
	if g.chroma == 3 {
		b.skip(1)
	}
	g.width, g.height = b.ue(), b.ue()
	if b.read(1) == 1 {
		// 4:2:0 has 2x2 chroma samples, 4:2:2 only subsamples horizontally.
		x, y := 1, 1
		if g.chroma == 1 || g.chroma == 2 {
			x = 2
		}
		if g.chroma == 1 {
			y = 2
		}
		g.left, g.right, g.top, g.bottom = x*b.ue(), x*b.ue(), y*b.ue(), y*b.ue()
	}
	g.depth = b.ue() + 8
	chromaDepth := b.ue() + 8
	return g, id, !b.invalid && g.width > g.left+g.right && g.height > g.top+g.bottom && g.depth <= 16 && g.depth == chromaDepth
}

type spsBits struct {
	data    []byte
	pos     int
	invalid bool
}

func (b *spsBits) skip(n int) {
	b.pos += n
	if b.pos > len(b.data)*8 {
		b.invalid = true
	}
}

func (b *spsBits) read(n int) int {
	if b.invalid || b.pos+n > len(b.data)*8 {
		b.invalid = true
		return 0
	}
	value := 0
	for range n {
		value = value<<1 | int((b.data[b.pos/8]>>(7-b.pos%8))&1)
		b.pos++
	}
	return value
}

func (b *spsBits) ue() int {
	zeros := 0
	for b.read(1) == 0 {
		zeros++
		if zeros > 16 || b.invalid {
			b.invalid = true
			return 0
		}
	}
	return 1<<zeros - 1 + b.read(zeros)
}
