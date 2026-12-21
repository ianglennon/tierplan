// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package dockertest

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/moby/moby/client"
)

// recordTB records how a test ended instead of ending the one that runs it.
type recordTB struct {
	testing.TB
	ended, msg string
}

func (r *recordTB) Helper() {}

func (r *recordTB) Skipf(format string, args ...any) {
	r.ended, r.msg = "skip", fmt.Sprintf(format, args...)
	runtime.Goexit()
}

func (r *recordTB) Fatalf(format string, args ...any) {
	r.ended, r.msg = "fail", fmt.Sprintf(format, args...)
	runtime.Goexit()
}

func TestRequireLocalImage(t *testing.T) {
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/images/present:dev/") {
			_, _ = w.Write([]byte(`{"Id":"sha256:1"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"No such image"}`))
	}))
	t.Cleanup(engine.Close)
	cli, err := client.New(client.WithHost("tcp://"+engine.Listener.Addr().String()), client.WithAPIVersion("1.52"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })

	for _, c := range []struct{ name, ref, require, ended string }{
		{"present", "present:dev", "1", ""},
		{"missing in a plain go test", "absent:dev", "", "skip"},
		{"missing under make", "absent:dev", "1", "fail"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(EnvRequireImages, c.require)
			rec := &recordTB{TB: t}
			done := make(chan struct{})
			go func() {
				defer close(done)
				RequireLocalImage(context.Background(), rec, cli, c.ref, "make some-image")
			}()
			<-done
			if rec.ended != c.ended {
				t.Fatalf("ended = %q (%s), want %q", rec.ended, rec.msg, c.ended)
			}
			if c.ended != "" && (!strings.Contains(rec.msg, c.ref) || !strings.Contains(rec.msg, "make some-image")) {
				t.Errorf("the message names neither the image nor its command: %s", rec.msg)
			}
		})
	}
}
