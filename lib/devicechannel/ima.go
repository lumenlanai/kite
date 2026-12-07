package devicechannel

import "encoding/binary"

// IMA ADPCM block codec for the 164-byte block shared by 0x01 uplink and 0x02
// speech frames: predictor int16 LE (sample 0), step index, reserved 00, then
// 319 nibbles low-first; the last high nibble is zero padding.

var imaIndex = [16]int{-1, -1, -1, -1, 2, 4, 6, 8, -1, -1, -1, -1, 2, 4, 6, 8}
var imaStep = [89]int{
	7, 8, 9, 10, 11, 12, 13, 14, 16, 17, 19, 21, 23, 25, 28, 31, 34, 37, 41, 45,
	50, 55, 60, 66, 73, 80, 88, 97, 107, 118, 130, 143, 157, 173, 190, 209, 230,
	253, 279, 307, 337, 371, 408, 449, 494, 544, 598, 658, 724, 796, 876, 963,
	1060, 1166, 1282, 1411, 1552, 1707, 1878, 2066, 2272, 2499, 2749, 3024, 3327,
	3660, 4026, 4428, 4871, 5358, 5894, 6484, 7132, 7845, 8630, 9493, 10442, 11487,
	12635, 13899, 15289, 16818, 18500, 20350, 22385, 24623, 27086, 29794, 32767,
}

func imaStepOnce(pred, index int, nibble byte) (int, int) {
	step := imaStep[index]
	diff := step >> 3
	if nibble&4 != 0 {
		diff += step
	}
	if nibble&2 != 0 {
		diff += step >> 1
	}
	if nibble&1 != 0 {
		diff += step >> 2
	}
	if nibble&8 != 0 {
		pred -= diff
	} else {
		pred += diff
	}
	if pred > 32767 {
		pred = 32767
	} else if pred < -32768 {
		pred = -32768
	}
	index += imaIndex[nibble&15]
	if index < 0 {
		index = 0
	} else if index > 88 {
		index = 88
	}
	return pred, index
}

// DecodeBlock returns the 320 PCM samples of one block. Caller validates the header.
func DecodeBlock(block []byte) [AudioSamples]int16 {
	var out [AudioSamples]int16
	pred := int(int16(binary.LittleEndian.Uint16(block[0:2])))
	index := int(block[2])
	if index > 88 {
		index = 88
	}
	out[0] = int16(pred)
	for i := 1; i < AudioSamples; i++ {
		b := block[4+(i-1)/2]
		nibble := b & 15
		if (i-1)%2 == 1 {
			nibble = b >> 4
		}
		pred, index = imaStepOnce(pred, index, nibble)
		out[i] = int16(pred)
	}
	return out
}

// EncodeBlock encodes 320 samples (shorter input is padded with silence).
// index carries the step index between blocks for quality; each block still
// stores its own state so a decoder never depends on a previous block.
func EncodeBlock(pcm []int16, index int) ([AudioBlockBytes]byte, int) {
	var s [AudioSamples]int16
	copy(s[:], pcm)
	var b [AudioBlockBytes]byte
	if index < 0 || index > 88 {
		index = 0
	}
	binary.LittleEndian.PutUint16(b[0:2], uint16(s[0]))
	b[2] = byte(index)
	pred := int(s[0])
	for i := 1; i < AudioSamples; i++ {
		step := imaStep[index]
		diff := int(s[i]) - pred
		var nibble byte
		if diff < 0 {
			nibble = 8
			diff = -diff
		}
		if diff >= step {
			nibble |= 4
			diff -= step
		}
		if diff >= step>>1 {
			nibble |= 2
			diff -= step >> 1
		}
		if diff >= step>>2 {
			nibble |= 1
		}
		pred, index = imaStepOnce(pred, index, nibble)
		if (i-1)%2 == 0 {
			b[4+(i-1)/2] = nibble
		} else {
			b[4+(i-1)/2] |= nibble << 4
		}
	}
	return b, index
}
