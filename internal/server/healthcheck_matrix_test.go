// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ianglennon/tierplan/internal/acme/acmetest"
	"github.com/ianglennon/tierplan/internal/selfupdate/exchange"
	"github.com/ianglennon/tierplan/internal/selfupdate/quiesce"
	"github.com/ianglennon/tierplan/proto/selfupdatewire"
)

// The container HEALTHCHECK runs `tierplan healthcheck`, which is Healthcheck with the certificate
// file HealthcheckCertFile names. A failing check restarts the container, so it must stay green in
// every TLS mode, with every public URL, and while either is switched at runtime (TLS-07).

const (
	matrixHTTPSURL      = "https://tierplan.example.com:8443"
	matrixOtherHTTPSURL = "https://other.example.com:9443"
)

// port is the port the server listens on, as the ":port" form the healthcheck reads from the
// listen address.
func (w *wireServer) port(t *testing.T) string {
	t.Helper()
	_, port, err := net.SplitHostPort(w.addr)
	if err != nil {
		t.Fatal(err)
	}
	return ":" + port
}

// probe runs the healthcheck as the Docker HEALTHCHECK does for this install.
func (w *wireServer) probe(t *testing.T) error {
	t.Helper()
	return Healthcheck(t.Context(), w.port(t), HealthcheckCertFile(w.cfg))
}

// modeEnv is the environment for one TLS mode. The certificate-file pair is written for host.
func modeEnv(t *testing.T, mode, host string) map[string]string {
	t.Helper()
	switch mode {
	case "self-signed":
		return map[string]string{"TIERPLAN_TLS_SELF_SIGNED": "true"}
	case "cert-file":
		dir := t.TempDir()
		crt, key := filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem")
		writePair(t, crt, key, host)
		return map[string]string{"TIERPLAN_TLS_CERT_FILE": crt, "TIERPLAN_TLS_KEY_FILE": key}
	}
	return map[string]string{}
}

func TestHealthcheckMatrix(t *testing.T) {
	for _, mode := range []string{"default", "self-signed", "cert-file"} {
		for name, pub := range map[string]string{"unset": "", "https": matrixHTTPSURL} {
			t.Run(mode+"/"+name+" public URL", func(t *testing.T) {
				env := modeEnv(t, mode, "tierplan.example.com")
				if pub != "" {
					env["TIERPLAN_PUBLIC_URL"] = pub
				}
				w := startWire(t, env, "")
				if err := w.probe(t); err != nil {
					t.Errorf("the container healthcheck: %v", err)
				}
			})
		}
	}
}

func TestHealthcheckMatrixIsGreenOverTLSFromFirstStart(t *testing.T) {
	w := startWire(t, nil, "")
	if err := w.probe(t); err != nil {
		t.Fatalf("a fresh install with no TLS variable: %v", err)
	}
	// The same port answers TLS, and /healthz is served over it to a client that trusts only the mirror.
	mirror, err := os.ReadFile(HealthcheckCertFile(w.cfg)) //nolint:gosec // the mirror under the test's own data directory
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(mirror) {
		t.Fatal("the mirror holds no certificate")
	}
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "localhost", MinVersion: tls.VersionTLS12}}
	t.Cleanup(tr.CloseIdleConnections)
	resp := wireGet(t, &http.Client{Transport: tr}, "https://"+w.addr+"/healthz", "")
	if resp.status != http.StatusOK {
		t.Errorf("https GET /healthz trusting only the mirror: status = %d, want 200", resp.status)
	}
}

func TestHealthcheckMatrixStaysGreenWhileThePublicURLFlips(t *testing.T) {
	w := startWire(t, map[string]string{"TIERPLAN_TLS_SELF_SIGNED": "true", "TIERPLAN_PUBLIC_URL": matrixHTTPSURL}, "")
	for _, pub := range []string{matrixHTTPSURL, matrixOtherHTTPSURL, "", matrixHTTPSURL} {
		w.srv.Instance().Apply("TierPlan", pub)
		if err := w.probe(t); err != nil {
			t.Errorf("public URL %q: the TLS probe: %v", pub, err)
		}
	}
}

func TestHealthcheckMatrixStillVerifiesTheCertificate(t *testing.T) {
	w := startWire(t, modeEnv(t, "cert-file", "tierplan.example.com"), "")
	if err := w.probe(t); err != nil {
		t.Fatalf("the install's own certificate: %v", err)
	}
	// Another certificate in the file is not the one the listener serves.
	dir := t.TempDir()
	other := filepath.Join(dir, "other.pem")
	writePair(t, other, filepath.Join(dir, "other.key"), "tierplan.example.com")
	if err := Healthcheck(t.Context(), w.port(t), other); err == nil {
		t.Error("a healthcheck trusting a different certificate passed")
	}
	// A file that cannot be read is an error that names it.
	missing := filepath.Join(t.TempDir(), "none.crt")
	if err := Healthcheck(context.Background(), w.port(t), missing); err == nil || !strings.Contains(err.Error(), "none.crt") {
		t.Errorf("a missing certificate file gave %v, want an error naming it", err)
	}
}

func TestHealthcheckMatrixStaysGreenAfterALiveReSign(t *testing.T) {
	clk := newStepClock(fixedNow)
	w := startWire(t, nil, "", WithTLSRefreshClock(clk))
	if err := w.probe(t); err != nil {
		t.Fatalf("before the re-sign: %v", err)
	}
	// A saved public URL names a host the certificate lacks, so the refresh loop signs again and the
	// mirror the probe trusts follows the certificate being served.
	before, err := os.ReadFile(HealthcheckCertFile(w.cfg)) //nolint:gosec // the mirror under the test's own data directory
	if err != nil {
		t.Fatal(err)
	}
	w.srv.Instance().Apply("TierPlan", matrixHTTPSURL)
	clk.Tick(t, selfSignedNameCheck)
	clk.WaitArmed(t)                                      // the loop arms again once Refresh has run
	after, err := os.ReadFile(HealthcheckCertFile(w.cfg)) //nolint:gosec // the mirror under the test's own data directory
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(before, after) {
		t.Fatal("the mirror still holds the certificate from before the re-sign, so nothing was signed")
	}
	if err := w.probe(t); err != nil {
		t.Errorf("after a live re-sign: %v", err)
	}
}

func TestHealthcheckMatrixStaysGreenAfterASuppliedPairIsReplaced(t *testing.T) {
	dir := t.TempDir()
	crt, key := filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem")
	writePair(t, crt, key, "a.example.com")
	clk := newStepClock(fixedNow)
	w := startWire(t, map[string]string{"TIERPLAN_TLS_CERT_FILE": crt, "TIERPLAN_TLS_KEY_FILE": key}, "", WithTLSRefreshClock(clk))
	if err := w.probe(t); err != nil {
		t.Fatalf("before the replacement: %v", err)
	}
	writePair(t, filepath.Join(dir, "b.pem"), filepath.Join(dir, "b.key"), "b.example.com")
	if err := os.Rename(filepath.Join(dir, "b.pem"), crt); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "b.key"), key); err != nil {
		t.Fatal(err)
	}
	clk.Tick(t, suppliedRecheck)
	clk.WaitArmed(t) // the loop arms again once Refresh has run
	if err := w.probe(t); err != nil {
		t.Errorf("after the supplied pair was replaced: %v", err)
	}
}

func TestHealthcheckWithNoCertificateFileNamesItAndProbesNothing(t *testing.T) {
	w := startWire(t, nil, "")
	err := Healthcheck(t.Context(), w.port(t), "")
	if err == nil || !strings.Contains(err.Error(), "no certificate file") {
		t.Errorf("an empty certificate file gave %v, want an error saying none was given", err)
	}
}

// notAnswering is the listen address of a server that takes a connection and says nothing: what a health check finds of
// a TierPlan that has stopped serving, with a port that stays the test's own.
func notAnswering(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	return ln.Addr().String()
}

// noted keeps the note of the container id in dataDir, written at when. The clock is never moved, so it stays as it is.
func noted(t *testing.T, dataDir, id string, when time.Time) {
	t.Helper()
	end := quiesce.Keep(t.Context(), dataDir, id, acmetest.NewClock(when), slog.New(slog.DiscardHandler))
	t.Cleanup(end)
}

// The server that carries out an update has closed, and the engine must not take it for one that has hung: its check
// passes by the note it keeps, and by nothing else (D-46).
func TestHealthcheckWhileQuiesced(t *testing.T) {
	const (
		self  = "1111111111111111111111111111111111111111111111111111111111111111"
		other = "2222222222222222222222222222222222222222222222222222222222222222"
	)
	w := startWire(t, nil, "")
	cert := HealthcheckCertFile(w.cfg)

	t.Run("the server answers", func(t *testing.T) {
		if err := HealthcheckOrQuiesced(t.Context(), w.port(t), cert, t.TempDir(), "", fixedNow); err != nil {
			t.Errorf("= %v", err)
		}
	})

	cases := []struct {
		name string
		id   string
		put  func(t *testing.T, dataDir string)
		ok   bool
	}{
		{"a fresh note", self, func(t *testing.T, dir string) { noted(t, dir, self, fixedNow.Add(-59*time.Second)) }, true},
		{"a stale note", self, func(t *testing.T, dir string) { noted(t, dir, self, fixedNow.Add(-61*time.Second)) }, false},
		{"the note of another container", self, func(t *testing.T, dir string) { noted(t, dir, other, fixedNow) }, false},
		{"no note", self, func(*testing.T, string) {}, false},
		{"a plan without a result", self, func(t *testing.T, dir string) {
			if err := exchange.Open(dir).WritePlan(selfupdatewire.Plan{UpdateID: "u1", CreatedAt: fixedNow}); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"a process that does not know its container", "", func(t *testing.T, dir string) { noted(t, dir, self, fixedNow) }, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir, listen := t.TempDir(), notAnswering(t)
			c.put(t, dir)
			err := HealthcheckOrQuiesced(t.Context(), listen, cert, dir, c.id, fixedNow)
			switch {
			case c.ok && err != nil:
				t.Errorf("= %v, want success", err)
			case !c.ok && (err == nil || !strings.Contains(err.Error(), "/healthz")):
				t.Errorf("= %v, want the error of the probe", err)
			}
		})
	}
}
