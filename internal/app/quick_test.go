package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestQuickConcurrencyAndCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{}, 100)
	done := make(chan struct{})
	var completed atomic.Int32
	go func() {
		defer close(done)
		runQuickBatch(ctx, make([]Profile, 50), func(ctx context.Context, _ Profile) QuickResult {
			started <- struct{}{}
			<-ctx.Done()
			return QuickResult{Status: "unreachable"}
		}, func(Profile, QuickResult) { completed.Add(1) })
	}()
	for range quickWorkers {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("probes not parallel")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("cancel did not stop batch")
	}
	if len(started) > 0 || completed.Load() != 0 {
		t.Fatal("unbounded probes or canceled check reported as offline")
	}
}

func TestQuickProbeThroughXray(t *testing.T) {
	core := integrationCore(t)
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	port, _ := freePort()
	upstream, err := startCore(ctx, core, directConfig(port), dir, port)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if upstream != nil {
			upstream.stop()
		}
	}()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer target.Close()
	profile := localProfile(port)
	if q := quickProbe(ctx, core, dir, profile, target.URL); q.Status != "ok" || q.Millis <= 0 {
		t.Fatal(q)
	}
	if q := quickProbe(ctx, core, dir, profile, target.URL+"/redirect"); q.Status != "unreachable" {
		t.Fatal("redirect counted as online", q)
	}
	upstream.stop()
	upstream = nil
	if q := quickProbe(ctx, core, dir, profile, target.URL); q.Status != "unreachable" {
		t.Fatal("request bypassed unavailable proxy", q)
	}
}

func TestQuickAPISelectionAndCleanup(t *testing.T) {
	s := testServer(t)
	core := integrationCore(t)
	s.store.Settings.CorePath = core
	s.store.Settings.Sources = []Source{{ID: "local"}}
	port, _ := freePort()
	p := localProfile(port)
	other := p
	other.ID = "other"
	bad := p
	bad.Supported = false
	bad.ID = "bad"
	s.store.Catalogs["local"] = Catalog{Profiles: []Profile{p, other, bad}}
	s.store.Settings.Proxy.SOCKSPort, _ = freePort()
	if err := s.startSelected(s.ctx); err != nil {
		t.Fatal(err)
	}
	live := s.runtime.process
	body := map[string]any{"ids": []string{"bad", "unknown"}}
	if w := call(s, "POST", "/api/tests/quick", body); w.Code != 400 {
		t.Fatal(w.Code)
	}
	s.quick[p.ID] = QuickResult{Status: "ok", Millis: 42}
	body["ids"] = []string{p.ID, p.ID, "bad", "unknown"}
	w := call(s, "POST", "/api/tests/quick", body)
	if w.Code != 202 || !strings.Contains(w.Body.String(), `"total":1`) {
		t.Fatal(w.Body.String())
	}
	if w := call(s, "POST", "/api/tests", map[string]string{"id": p.ID, "kind": "geo"}); w.Code != 409 {
		t.Fatal("concurrent diagnostics accepted")
	}
	if w := call(s, "POST", "/api/tests/cancel", nil); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	s.jobs.Wait()
	if s.job.Running || len(s.quick) != 1 || s.quick[p.ID].Millis != 42 || s.runtime.process != live || !live.running() {
		t.Fatal("cancel broke runtime or left pending results")
	}
	w = call(s, "POST", "/api/tests/quick", body)
	if w.Code != 202 {
		t.Fatal(w.Body.String())
	}
	s.jobs.Wait()
	if s.quick[p.ID].Status != "unreachable" || s.job.Progress.Completed != 1 || len(s.quick) != 1 {
		t.Fatal(s.job, s.quick)
	}
	if s.runtime.process != live || !live.running() {
		t.Fatal("active profile was replaced")
	}
	entries, err := os.ReadDir(s.store.Dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), "run-") && !strings.HasSuffix(live.dir, entry.Name()) {
			t.Fatal("leaked diagnostic process directory")
		}
	}
}
