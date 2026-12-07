package daemon

// stripCSIAndCR is the former DSH helper, kept test-only for live CLI assertions.
func stripCSIAndCR(data []byte) []byte {
	out := make([]byte, 0, len(data))
	for i := 0; i < len(data); {
		if data[i] == 0x1b && i+1 < len(data) && data[i+1] == '[' {
			i += 2
			for i < len(data) {
				b := data[i]
				i++
				if b >= 0x40 && b <= 0x7e {
					break
				}
			}
			continue
		}
		if data[i] != '\r' {
			out = append(out, data[i])
		}
		i++
	}
	return out
}
