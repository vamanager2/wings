package installers

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

// TestLive installs from the real sources. It downloads a few hundred MB, so
// it only runs with VAM2_LIVE_INSTALLERS=1.
func TestLive(t *testing.T) {
	if os.Getenv("VAM2_LIVE_INSTALLERS") != "1" {
		t.Skip("set VAM2_LIVE_INSTALLERS=1 to install from the real sources")
	}
	errRan := errors.New("installer would run here")
	for _, name := range Names() {
		t.Run(name, func(t *testing.T) {
			dir := dirFiles(t.TempDir())
			var ran *RunSpec
			c := &Context{
				Files:   dir,
				Vars:    map[string]string{},
				Log:     func(s string) { t.Log(s) },
				TempDir: t.TempDir(),
				Windows: true,
				Run: func(_ context.Context, spec RunSpec) error {
					ran = &spec
					return errRan
				},
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			install, _ := Get(name)
			res, err := install(ctx, c)
			if name == "forge" || name == "neoforge" {
				if !errors.Is(err, errRan) || ran == nil {
					t.Fatalf("got %v", err)
				}
				t.Logf("would run the installer with Java %d", ran.Java)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("java %d", res.Java)
		})
	}
}
