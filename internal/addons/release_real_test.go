package addons

import (
	"context"
	"io"
	"os"
	"path"
	"path/filepath"
	"testing"
)

// TestRealReleases unpacks the real pinned archives from a local directory
// (ROOMNODE_RELEASE_DIR, holding the files named as in their URLs) into
// ROOMNODE_RELEASE_OUT, for checking the layout by hand. Skipped by default.
func TestRealReleases(t *testing.T) {
	src, out := os.Getenv("ROOMNODE_RELEASE_DIR"), os.Getenv("ROOMNODE_RELEASE_OUT")
	if src == "" || out == "" {
		t.Skip("set ROOMNODE_RELEASE_DIR and ROOMNODE_RELEASE_OUT")
	}
	for _, arch := range []string{"amd64", "arm64"} {
		l := &LocalInstaller{
			BaseDir: filepath.Join(out, arch), GOARCH: arch,
			Fetch: func(_ context.Context, u string, w io.Writer) error {
				f, err := os.Open(filepath.Join(src, path.Base(u)))
				if err != nil {
					return err
				}
				defer f.Close()
				_, err = io.Copy(w, f)
				return err
			},
		}
		for name := range Releases {
			if err := l.Install(context.Background(), name, Want{}); err != nil {
				t.Fatal(err)
			}
		}
		l.Wait()
		for name := range Releases {
			st, _ := l.InstallStatus(context.Background(), name)
			if st.State != InstallDone {
				t.Errorf("%s %s: %+v", arch, name, st)
			}
		}
	}
}
