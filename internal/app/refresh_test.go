package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRecheckCachedCompatibility(t *testing.T) {
	s := testServer(t)
	profiles, err := ParseProfiles("s", []byte(fixture))
	if err != nil {
		t.Fatal(err)
	}
	profiles[0].Supported = false
	profiles[0].Reason = "old rejection"
	s.store.Catalogs["s"] = Catalog{Profiles: profiles}
	if err := s.store.SaveCatalogs(); err != nil {
		t.Fatal(err)
	}
	loaded, err := OpenStore(s.store.Dir)
	if err != nil {
		t.Fatal(err)
	}
	p := loaded.Catalogs["s"].Profiles[0]
	if !p.Supported || p.Reason != "" || p.ID != profiles[0].ID {
		t.Fatal("cached compatibility was not re-evaluated")
	}
}

func TestIndependentCatalogRefreshAndRecovery(t *testing.T) {
	core := integrationCore(t)
	ctx := context.Background()
	s := testServer(t)
	upPort, _ := freePort()
	up, err := startCore(ctx, core, directConfig(upPort), s.store.Dir, upPort)
	if err != nil {
		t.Fatal(err)
	}
	defer up.stop()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	defer target.Close()
	src := Source{ID: "local", Name: "Local"}
	old := localProfile(upPort)
	s.store.Settings.CorePath = core
	s.store.Settings.Sources = []Source{src}
	s.store.Settings.Proxy.SOCKSPort, _ = freePort()
	s.store.Catalogs[src.ID] = Catalog{Profiles: []Profile{old}}
	if err := s.startSelected(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { s.runtime.Stop() }()
	verify := func() {
		t.Helper()
		if ok, active := s.runtime.Status(); !ok || active != old.ID {
			t.Fatal("wrong runtime selection")
		}
		client := proxyClient(s.store.Settings.Proxy)
		defer client.CloseIdleConnections()
		if _, err := request(ctx, client, target.URL); err != nil {
			t.Fatal("previous proxy unusable:", err)
		}
	}
	verify()
	original := s.runtime.process
	refresh := func(raw string) {
		t.Helper()
		ps, err := ParseProfiles(src.ID, []byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.acceptCatalog(ctx, src, Catalog{Profiles: ps}); err != nil {
			t.Fatal(err)
		}
		if len(s.store.Catalogs[src.ID].Profiles) != len(ps) {
			t.Fatal("catalog not replaced")
		}
	}
	reload := func() {
		t.Helper()
		s.runtime.Stop()
		loaded, err := OpenStore(s.store.Dir)
		if err != nil {
			t.Fatal(err)
		}
		s.store = loaded
		if err = s.startSelected(ctx); err != nil {
			t.Fatal(err)
		}
		verify()
	}
	other := strings.Replace(fixture, "Netherlands", "Another", 1)
	bad := strings.Replace(string(old.Config), `"protocol":"socks"`, `"protocol":"unknown"`, 1)
	refresh("[" + other + "," + bad + "]")
	if len(s.store.Catalogs[src.ID].Profiles) != 2 || s.store.Catalogs[src.ID].Profiles[1].Supported || s.runtime.process != original {
		t.Fatal("bad replacement displaced live configuration or blocked unrelated profiles")
	}
	verify()
	refresh(other)
	refresh(other)
	if s.runtime.process != original {
		t.Fatal("removal interrupted proxy")
	}
	reload()
	state := call(s, "GET", "/api/state", nil).Body.String()
	if !strings.Contains(state, `"previous":{"id"`) || strings.Contains(state, "vnext") || strings.Contains(state, "servers") || strings.Contains(state, `"config":`) {
		t.Fatal("saved profile is missing or private config leaked")
	}
	if w := call(s, "DELETE", "/api/sources/local", nil); w.Code != 409 {
		t.Fatal("removed source of live backup")
	}
	changed := s.store.Settings.Proxy
	changed.SOCKSPort, _ = freePort()
	if w := call(s, "POST", "/api/settings", map[string]any{"proxy": changed, "corePath": core, "refreshMinutes": 180}); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	verify()
	// Supported by the importer, invalid when Xray parses the transport.
	rejected := strings.Replace(string(old.Config), `"protocol":"socks"`, `"protocol":"socks","streamSettings":{"network":"invalid-transport"}`, 1)
	refresh(rejected)
	if !s.store.Catalogs[src.ID].Profiles[0].Supported || s.store.previousProfile() == nil {
		t.Fatal("Xray rejection discarded backup")
	}
	reload()
	before := s.runtime.process
	refresh(string(old.Config))
	if s.store.previousProfile() != nil || s.runtime.process != before {
		t.Fatal("restoring unchanged config should not restart the proxy")
	}
	refresh(other)
	updated := strings.Replace(string(old.Config), `"tag":"upstream"`, `"tag":"new-upstream"`, 1)
	refresh(updated)
	if s.store.previousProfile() != nil || s.runtime.process == before {
		t.Fatal("corrected config did not replace backup")
	}
	verify()
	reload()
	if s.store.previousProfile() != nil {
		t.Fatal("backup returned after restart")
	}
	refresh(other)
	if w := call(s, "POST", "/api/select", map[string]string{"id": s.store.Catalogs[src.ID].Profiles[0].ID}); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if s.store.previousProfile() != nil || s.store.Catalogs[src.ID].Previous != nil {
		t.Fatal("stale backup after explicit switch")
	}
}

func TestRefreshWhileStoppedRetainsLastStartedProfile(t *testing.T) {
	s := testServer(t)
	p := localProfile(23456)
	src := Source{ID: p.SourceID, Name: "Local"}
	s.store.Settings.Selected = p.ID
	s.store.Settings.SelectedSource = src.ID
	s.store.Settings.Sources = []Source{src}
	s.store.Catalogs[src.ID] = Catalog{Profiles: []Profile{p}}
	if err := s.store.SaveSettings(); err != nil {
		t.Fatal(err)
	}
	other, _ := ParseProfiles(src.ID, []byte(fixture))
	if err := s.acceptCatalog(s.ctx, src, Catalog{Profiles: other}); err != nil {
		t.Fatal(err)
	}
	if running, _ := s.runtime.Status(); running {
		t.Fatal("refresh started stopped proxy")
	}
	loaded, err := OpenStore(s.store.Dir)
	if err != nil {
		t.Fatal(err)
	}
	recovered, ok := loaded.StartupProfile()
	if !ok || recovered.ID != p.ID {
		t.Fatal("wrong startup fallback")
	}
	if w := call(s, "DELETE", "/api/sources/local", nil); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if _, ok := s.store.StartupProfile(); ok {
		t.Fatal("deleted source still in use")
	}
}

func TestRefreshInvalidatesOnlyChangedMeasurements(t *testing.T) {
	s := testServer(t)
	orig, _ := ParseProfiles("s", []byte("["+fixture+","+strings.Replace(fixture, "Netherlands", "Other", 1)+"]"))
	for _, p := range orig {
		s.quick[p.ID] = QuickResult{Status: "ok"}
		s.results[p.ID+":latency"] = TestResult{}
	}
	next := append([]Profile(nil), orig...)
	next[0].Config, _ = json.Marshal(json.RawMessage(orig[0].Config))
	next[1].Config = []byte(strings.Replace(string(orig[1].Config), "example.invalid", "new.invalid", 1))
	s.invalidateResults(Catalog{Profiles: orig}, Catalog{Profiles: next})
	if len(s.quick) != 1 || len(s.results) != 1 || s.quick[orig[0].ID].Status != "ok" {
		t.Fatal("stale measurements or lost unchanged results")
	}
}
