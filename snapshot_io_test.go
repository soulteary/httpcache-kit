package httpcache

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	vfs "github.com/soulteary/vfs-kit"
)

type snapshotReadFS struct {
	vfs.VFS
	bodyBytes int
}

func (fs *snapshotReadFS) Open(path string) (vfs.RFile, error) {
	file, err := fs.VFS.Open(path)
	if err != nil || !strings.HasPrefix(path, bodyPrefix) {
		return file, err
	}
	return &snapshotReadFile{file, fs}, nil
}

type snapshotReadFile struct {
	vfs.RFile
	fs *snapshotReadFS
}

func (f *snapshotReadFile) Read(buf []byte) (int, error) {
	n, err := f.RFile.Read(buf)
	f.fs.bodyBytes += n
	return n, err
}

func snapshotHTTPFixture(t testing.TB, size int, snapshot, discovery, vary bool) (*cache, *Handler, *http.Request) {
	t.Helper()
	cfg := &CacheConfig{Integrity: IntegritySHA256}
	if snapshot {
		cfg.VerifiedSnapshotMaxBytes = 8 << 20
		cfg.VerifiedSnapshotBudgetBytes = 32 << 20
	}
	ec, err := NewDiskCacheWithConfig(t.TempDir(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ec.Close() })
	c := ec.(*cache)
	req := httptest.NewRequest(http.MethodGet, "http://cache.test/package.deb", nil)
	req.Header.Set("Accept-Language", "en")
	k := NewRequestKey(req)
	keys := []string{k.String()}
	header := http.Header{"Date": {Clock().Format(http.TimeFormat)}, "Cache-Control": {"max-age=3600"}, "Content-Type": {"application/octet-stream"}, "Content-Length": {strconv.Itoa(size)}}
	if vary {
		header.Set("Vary", "Accept-Language")
		keys = append(keys, k.Vary("Accept-Language", req).String())
	}
	if err := c.Store(NewResourceBytes(http.StatusOK, bytes.Repeat([]byte("a"), size), header), keys...); err != nil {
		t.Fatal(err)
	}
	h := NewHandlerWithOptions(c, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("warm hit contacted origin") }), &HandlerOptions{VaryMetadataLookup: discovery})
	return c, h, req
}

func TestSnapshotHTTPSourceBytes(t *testing.T) {
	const size = 256 << 10
	const partial = 64 << 10
	for _, tc := range []struct {
		name                      string
		snapshot, discovery, vary bool
		verified                  int
	}{
		{"ordinary", false, false, false, 1}, {"ordinary-snapshot", true, false, false, 1},
		{"vary", false, false, true, 2}, {"vary-snapshot", true, false, true, 2},
		{"vary-discovery", false, true, true, 1}, {"vary-both", true, true, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, h, r := snapshotHTTPFixture(t, size, tc.snapshot, tc.discovery, tc.vary)
			fs := &snapshotReadFS{VFS: c.fs}
			c.fs = fs
			for _, method := range []string{"GET", "HEAD", "Range"} {
				req := r.Clone(r.Context())
				status, wire, read := http.StatusOK, size, tc.verified*size
				switch method {
				case "GET":
					if !tc.snapshot {
						read += size
					}
				case "HEAD":
					req.Method = http.MethodHead
					wire = 0
				case "Range":
					req.Header.Set("Range", "bytes=0-65535")
					status, wire = http.StatusPartialContent, partial
					read += partial
				}
				w := httptest.NewRecorder()
				fs.bodyBytes = 0
				h.ServeHTTP(w, req)
				if w.Code != status || w.Body.Len() != wire || fs.bodyBytes != read {
					t.Fatalf("%s: status %d, body %d, source read %d; want %d, %d, %d", method, w.Code, w.Body.Len(), fs.bodyBytes, status, wire, read)
				}
			}
		})
	}
}

type snapshotSink struct{ header http.Header }

func (w snapshotSink) Header() http.Header         { return w.header }
func (w snapshotSink) WriteHeader(int)             {}
func (w snapshotSink) Write(b []byte) (int, error) { return len(b), nil }

func BenchmarkSnapshotDiskGET(b *testing.B) {
	for _, size := range []int{64 << 10, 8 << 20, 9 << 20} {
		for _, on := range []bool{false, true} {
			b.Run(fmt.Sprintf("%d/snapshot=%t", size, on), func(b *testing.B) {
				_, h, r := snapshotHTTPFixture(b, size, on, false, false)
				h.ServeHTTP(snapshotSink{make(http.Header)}, r)
				b.ReportAllocs()
				b.SetBytes(int64(size))
				for b.Loop() {
					h.ServeHTTP(snapshotSink{make(http.Header)}, r)
				}
			})
		}
	}
}
