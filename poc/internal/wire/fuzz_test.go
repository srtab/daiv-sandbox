package wire

import (
	"bytes"
	"runtime"
	"testing"
)

func FuzzReadMsg(f *testing.F) {
	f.Add([]byte{0, 0, 0, 2, '{', '}'})
	f.Add([]byte{0, 0, 0, 10, 'a'})
	f.Add([]byte{0xff, 0xff, 0xff, 0xff})
	f.Add([]byte{0, 0, 0, 0})
	f.Fuzz(func(t *testing.T, data []byte) {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_ = ReadMsg(bytes.NewReader(data), &Request{})
		runtime.ReadMemStats(&after)
		if after.TotalAlloc-before.TotalAlloc > uint64(4*len(data)+(64<<10)) {
			t.Fatalf("allocated %d bytes for %d input bytes", after.TotalAlloc-before.TotalAlloc, len(data))
		}
	})
}
