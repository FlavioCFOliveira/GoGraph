package shapegen

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestDownloadsKeepNoConnection: a dataset download leaves no connection, and so no
// goroutine, behind (rmp #3975).
func TestDownloadsKeepNoConnection(t *testing.T) {
	testfw.Begin(t)
	const body = "archive"
	for _, tc := range []struct {
		name     string
		download func(url, dest string) error
	}{
		{"graphalytics", downloadGraphalytics},
		{"snap", downloadSNAP},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(body)) // the download reports a short body
			}))
			defer srv.Close()
			before := goleak.IgnoreCurrent()
			dest := filepath.Join(t.TempDir(), "archive")
			if err := tc.download(srv.URL, dest); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(dest) // #nosec G304 -- a file of the test's own directory.
			if err != nil || string(got) != body {
				t.Fatalf("downloaded %q, %v", got, err)
			}
			// Before the server closes, which would end a kept connection.
			if err := goleak.Find(before); err != nil {
				t.Error(err)
			}
		})
	}
}
