package httpcache

import (
	"bytes"
	"testing"

	"lukechampine.com/blake3"
)

func TestStageFingerprintMatchesBLAKE3(t *testing.T) {
	for _, size := range []int{0, 1, 63, 64, 65, 1023, 1024, 1025, 2048, 3072, 4096, 5120, 16383, 16384, 16385, 32768, 98304, 123457, 262144, 393339} {
		data := make([]byte, size)
		for i := range data {
			data[i] = byte(i*157 ^ i>>2 ^ i>>8)
		}
		for _, chunk := range []int{1, 63, 64, 65, 1001, 1024, 4096, 16384, 32768, 131072} {
			var h stageFingerprint
			for p := data; len(p) > 0; {
				n := min(chunk, len(p))
				_, _ = h.Write(p[:n])
				p = p[n:]
			}
			got := h.Sum(nil)
			want := blake3.Sum256(data)
			if !bytes.Equal(got, want[:]) {
				t.Fatalf("size %d chunk %d: got %x, want %x", size, chunk, got, want)
			}
		}
	}
}
