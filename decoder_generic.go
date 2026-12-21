package rapidyenc

func decodeGeneric(dest, src []byte, state decodeState) (nSrc int, decoded []byte, pState decodeState, end decodeEnd, err error) {
	if len(src) < 1 {
		return 0, nil, state, endNone, nil
	}

	dotUnstuffing := true
	length := len(src)
	pos := 0
	write := 0

	checkEnd := func(s decodeState) bool {
		if pos >= length {
			state = s
			return true
		}
		return false
	}

	switch state {
	case stateCRLF:
		goto stateCRLF
	case stateEQ:
		goto stateEQ
	case stateCR:
		goto stateCR
	case stateNone:
		goto done
	case stateCRLFDT:
		goto stateCRLFDT
	case stateCRLFDTCR:
		goto stateCRLFDTCR
	case stateCRLFEQ:
		goto stateCRLFEQ
	}

stateCRLFEQ:
	if src[pos] == 'y' {
		state = stateNone
		return pos + 1, dest[:write], state, endControl, nil
	}
stateEQ:
	{
		c := src[pos]
		dest[write] = c - 42 - 64
		write++
		pos++
		if c != '\r' {
			goto done
		}
		if ok := checkEnd(stateCR); ok {
			return pos, dest[:write], state, endNone, nil
		}
	}
stateCR:
	if src[pos] != '\n' {
		goto done
	}
	pos++
	if ok := checkEnd(stateCRLF); ok {
		return pos, dest[:write], state, endNone, nil
	}
stateCRLF:
	if dotUnstuffing && src[pos] == '.' {
		pos++
		if ok := checkEnd(stateCRLFDT); ok {
			return pos, dest[:write], state, endNone, nil
		}
	} else if src[pos] == '=' {
		pos++
		if ok := checkEnd(stateCRLFEQ); ok {
			return pos, dest[:write], state, endNone, nil
		}
		goto stateCRLFEQ
	} else {
		goto done
	}
stateCRLFDT:
	if dotUnstuffing && src[pos] == '\r' {
		pos++
		if ok := checkEnd(stateCRLFDTCR); ok {
			return pos, dest[:write], state, endNone, nil
		}
	} else if dotUnstuffing && src[pos] == '=' {
		pos++
		if ok := checkEnd(stateCRLFEQ); ok {
			return pos, dest[:write], state, endNone, nil
		}
		goto stateCRLFEQ
	} else {
		goto done
	}
stateCRLFDTCR:
	if src[pos] == '\n' {
		if dotUnstuffing {
			state = stateCRLF
			return pos + 1, dest[:write], state, endArticle, nil
		} else {
			pos++
			checkEnd(stateCRLF)
			goto stateCRLF
		}
	}

done:
	for ; pos <= length-3; pos++ {
		c := src[pos]
		switch src[pos] {
		case '\r':
			if src[pos+1] == '\n' {
				if dotUnstuffing && src[pos+2] == '.' {
					pos += 3
					if ok := checkEnd(stateCRLFDT); ok {
						return pos, dest[:write], state, endNone, nil
					}
					switch src[pos] {
					case '\r':
						pos++
						if ok := checkEnd(stateCRLFDTCR); ok {
							return pos, dest[:write], state, endNone, nil
						}
						if src[pos] == '\n' {
							state = stateCRLF
							return pos + 1, dest[:write], state, endArticle, nil
						}
						pos--
					case '=':
						pos++
						if ok := checkEnd(stateCRLFEQ); ok {
							return pos, dest[:write], state, endNone, nil
						}
						if src[pos] == 'y' {
							state = stateNone
							return pos + 1, dest[:write], state, endControl, nil
						}
						c := src[pos]
						dest[write] = c - 42 - 64
						write++
						if c == '\r' {
							// step back so the loop's pos++ re-examines the \r
							pos--
						}
					default:
						pos--
					}
				} else if src[pos+2] == '=' {
					pos += 3
					if ok := checkEnd(stateCRLFEQ); ok {
						return pos, dest[:write], state, endNone, nil
					}
					if src[pos] == 'y' {
						state = stateNone
						return pos + 1, dest[:write], state, endControl, nil
					}
					c := src[pos]
					dest[write] = c - 42 - 64
					write++
					if c == '\r' {
						pos--
					}
				}
			}
			fallthrough
		case '\n':
			continue
		case '=':
			c = src[pos+1]
			dest[write] = c - 42 - 64
			write++
			if c != '\r' {
				pos++
			}
			continue
		default:
			dest[write] = c - 42
			write++
		}
	}

	state = stateNone

	// 2nd last char
	if pos == length-2 {
		c := src[pos]
		switch c {
		case '\r':
			if src[pos+1] == '\n' {
				state = stateCRLF
				return length, dest[:write], state, endNone, nil
			}
			fallthrough
		case '\n':
			break
		case '=':
			c = src[pos+1]
			dest[write] = c - 42 - 64
			write++
			if c != '\r' {
				pos++
			}
			break
		default:
			dest[write] = c - 42
			write++
		}
		pos++
	}

	// do final char; we process this separately to prevent an overflow if the final char is '='
	if pos == length-1 {
		c := src[pos]
		if c != '\n' && c != '\r' && c != '=' {
			dest[write] = c - 42
			write++
		} else {
			switch c {
			case '=':
				state = stateEQ
			case '\r':
				state = stateCR
			default:
				state = stateNone
			}
		}
		pos++
	}

	return pos, dest[:write], state, endNone, nil
}
