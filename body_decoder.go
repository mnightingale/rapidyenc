package rapidyenc

// bodyDecoder decodes the body of a yEnc part. It carries the decode state from
// one call to the next and finds where the body ends, so its caller only
// decides where the decoded bytes go.
type bodyDecoder struct {
	state decodeState
}

// start begins a body, which starts at the start of a line.
func (b *bodyDecoder) start() {
	b.state = stateCRLF
}

// decode decodes src into dst, taking no more of src than dst has room for. It
// returns how much of src it consumed, the decoded bytes at the start of dst,
// and where the body ended:
//
//   - endNone: not yet; the body goes on in the rest of src or the next input.
//   - endControl: at a "=y" line, which is left unconsumed for the header parser.
//   - endArticle: at the "\r\n.\r\n" that ends the article, which is consumed.
//
// A "=" right after a line break is left unconsumed when it is the last byte
// taken, so a "=y" line is always found whole, however the input is split.
func (b *bodyDecoder) decode(dst, src []byte) (consumed int, decoded []byte, end decodeEnd, err error) {
	consumed, decoded, end, err = b.decodeOnce(dst, src)
	if err == nil && consumed == 0 && end == endNone && len(dst) < 2 && len(src) >= 2 {
		// Room for one byte, and the next byte is that "=": decode it with the
		// byte after it, which together decode to at most one byte.
		var scratch [2]byte
		consumed, decoded, end, err = b.decodeOnce(scratch[:], src)
		decoded = dst[:copy(dst, decoded)]
	}
	return consumed, decoded, end, err
}

func (b *bodyDecoder) decodeOnce(dst, src []byte) (consumed int, decoded []byte, end decodeEnd, err error) {
	src = src[:min(len(src), len(dst))]
	consumed, decoded, b.state, end, err = decodeIncremental(dst, src, b.state)
	if err != nil {
		return consumed, decoded, end, err
	}

	switch end {
	case endNone:
		if b.state == stateCRLFEQ {
			b.state = stateCRLF
			consumed--
		}
	case endControl:
		consumed -= len("=y")
	}
	return consumed, decoded, end, nil
}
