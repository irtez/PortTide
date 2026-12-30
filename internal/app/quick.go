package app

import (
	"context"
	"errors"
	"net/http"
	"os"
	"sync"
	"time"
)

const quickWorkers = 8
const quickTimeout = 3 * time.Second
const latencyURL = "https://www.gstatic.com/generate_204"

type QuickResult struct {
	Status string    `json:"status"`
	Millis int64     `json:"ms,omitempty"`
	At     time.Time `json:"at"`
}

func (s *Server) currentProfile(p Profile) bool {
	current, ok := s.store.Catalogs[p.SourceID].lookup(p.ID)
	return ok && current.Supported && sameConfig(p, current)
}

func (s *Server) invalidateResults(before, after Catalog) {
	for _, p := range before.Profiles {
		next, ok := after.lookup(p.ID)
		if ok && next.Supported && sameConfig(p, next) {
			continue
		}
		delete(s.quick, p.ID)
		for _, k := range []string{"latency", "speed", "geo"} {
			delete(s.results, p.ID+":"+k)
		}
	}
}

func (s *Server) quickTest(w http.ResponseWriter, r *http.Request) {
	var in struct {
		IDs []string `json:"ids"`
	}
	if !decode(w, r, &in) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.job.Running || s.update.Installing {
		fail(w, 409, errors.New("Дождитесь окончания текущей операции."))
		return
	}
	core, root := resolveCore(s.store.Settings.CorePath), s.store.Dir
	if info, err := os.Stat(core); err != nil || info.IsDir() {
		fail(w, 400, errors.New("Xray не найден. Проверьте путь в настройках."))
		return
	}
	if len(in.IDs) == 0 || len(in.IDs) > 32*512 {
		fail(w, 400, errors.New("Выберите профили для проверки."))
		return
	}
	// The client can only name profiles from configured sources, never a URL
	// or a proxy address. Resolve once to freeze this run's filtered selection.
	available := make(map[string]Profile)
	for _, src := range s.store.Settings.Sources {
		for _, p := range s.store.Catalogs[src.ID].Profiles {
			if p.Supported {
				available[p.ID] = p
			}
		}
	}
	profiles := make([]Profile, 0, len(in.IDs))
	for _, id := range in.IDs {
		if p, ok := available[id]; ok {
			profiles = append(profiles, p)
			delete(available, id)
		}
	}
	if len(profiles) == 0 {
		fail(w, 400, errors.New("Нет доступных для проверки профилей."))
		return
	}
	prior := make(map[string]QuickResult, len(profiles))
	for _, p := range profiles {
		if result, ok := s.quick[p.ID]; ok {
			prior[p.ID] = result
		}
		s.quick[p.ID] = QuickResult{Status: "pending"}
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.jobCancel = cancel
	now := time.Now().UTC()
	s.job = Job{ID: token()[:16], Kind: "quick", Running: true, StartedAt: now,
		Progress: TestProgress{Phase: "quick", StartedAt: now, Total: len(profiles)}}
	s.jobs.Add(1)
	go func() {
		defer s.jobs.Done()
		defer cancel()
		runQuickBatch(ctx, profiles, func(ctx context.Context, p Profile) QuickResult {
			return quickProbe(ctx, core, root, p, latencyURL)
		}, func(p Profile, result QuickResult) {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.job.Progress.Completed++
			if s.currentProfile(p) {
				s.quick[p.ID] = result
			}
		})
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, p := range profiles {
			if s.quick[p.ID].Status == "pending" {
				if old, ok := prior[p.ID]; ok {
					s.quick[p.ID] = old
				} else {
					delete(s.quick, p.ID)
				}
			}
		}
		s.job.Running = false
		s.jobCancel = nil
	}()
	send(w, 202, s.job)
}

// One bounded queue covers simple profiles and multi-outbound balancers alike.
func runQuickBatch(ctx context.Context, profiles []Profile, probe func(context.Context, Profile) QuickResult, report func(Profile, QuickResult)) {
	queue := make(chan Profile)
	var wg sync.WaitGroup
	for range min(quickWorkers, len(profiles)) {
		wg.Go(func() {
			for p := range queue {
				if ctx.Err() != nil {
					return
				}
				attempt, cancel := context.WithTimeout(ctx, quickTimeout)
				result := probe(attempt, p)
				cancel()
				if ctx.Err() != nil {
					return
				}
				result.At = time.Now().UTC()
				report(p, result)
			}
		})
	}
dispatch:
	for _, p := range profiles {
		select {
		case <-ctx.Done():
			break dispatch
		case queue <- p:
		}
	}
	close(queue)
	wg.Wait()
}

func quickProbe(ctx context.Context, core, root string, p Profile, target string) QuickResult {
	// Xray validates the generated config during launch. Avoid a separate
	// validation process and the warmup used by detailed diagnostics.
	localError := QuickResult{Status: "error"}
	proxy, cfg, err := probeConfig(p)
	if err != nil {
		return localError
	}
	proc, err := startCore(ctx, core, cfg, root, proxy.SOCKSPort)
	if err != nil {
		return localError
	}
	defer proc.stop()
	client := proxyClient(proxy)
	defer client.CloseIdleConnections()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return localError
	}
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return QuickResult{Status: "unreachable"}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return QuickResult{Status: "unreachable"}
	}
	return QuickResult{Status: "ok", Millis: max(1, time.Since(start).Milliseconds())}
}
