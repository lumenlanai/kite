package devicechannel

import (
	"math"
	"testing"
)

func TestIMARoundTrip(t *testing.T) {
	src := make([]int16, 16000)
	for i := range src {
		src[i] = int16(8000 * math.Sin(2*math.Pi*440*float64(i)/16000))
	}
	index := 0
	var errSum, sigSum float64
	for off := 0; off < len(src); off += AudioSamples {
		end := off + AudioSamples
		if end > len(src) {
			end = len(src)
		}
		var block [AudioBlockBytes]byte
		block, index = EncodeBlock(src[off:end], index)
		if block[3] != 0 || block[163]&0xf0 != 0 || block[2] > 88 {
			t.Fatalf("invalid header at %d", off)
		}
		frame := AudioFrame{TurnID: 1, Seq: 0, Block: block}
		if _, err := ParseAudio(frame.Bytes()); err != nil {
			t.Fatal(err)
		}
		out := DecodeBlock(block[:])
		for i := off; i < end; i++ {
			d := float64(out[i-off]) - float64(src[i])
			errSum += d * d
			sigSum += float64(src[i]) * float64(src[i])
		}
	}
	if snr := 10 * math.Log10(sigSum/errSum); snr < 20 {
		t.Fatalf("SNR %.1f dB", snr)
	}
}
