// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package buildserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.opentelemetry.io/otelc/tool/ex"
	"go.opentelemetry.io/otelc/tool/internal/compileindex"
	"go.opentelemetry.io/otelc/tool/internal/pkgload"
	"go.opentelemetry.io/otelc/tool/internal/rule"
	"go.opentelemetry.io/otelc/tool/internal/session"
	"go.opentelemetry.io/otelc/tool/util"
)

func fakeSingleClosure(imp string) map[string]string {
	return map[string]string{imp: "/cache/" + imp + ".a"}
}

func fakeClosures(importPaths []string) map[string]map[string]string {
	out := make(map[string]map[string]string, len(importPaths))
	for _, imp := range importPaths {
		out[imp] = fakeSingleClosure(imp)
	}
	return out
}

func absTestPath(parts ...string) string {
	return filepath.Join(append([]string{os.TempDir()}, parts...)...)
}

func testRuleSets() []*rule.InstRuleSet {
	setA := rule.NewInstRuleSet("example.com/app")
	setA.SetPackageName("app")
	setA.AddFuncRule(absTestPath("src", "app", "a.go"), &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "hook-a",
			Imports: map[string]string{"h": "example.com/hook/a"},
		},
		Func: "Handle",
	})
	setA.AddIgnoredCallFile(absTestPath("src", "app", "ignored.go"))

	setB := rule.NewInstRuleSet("example.com/lib")
	setB.SetPackageName("lib")
	setB.AddFuncRule(absTestPath("src", "lib", "b.go"), &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{
			Name:    "hook-b",
			Imports: map[string]string{"hb": "example.com/hook/b", "hc": "example.com/hook/c"},
		},
		Func: "Run",
	})

	return []*rule.InstRuleSet{setA, setB}
}

func TestServerTransportAuthAndFallback(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Run("uds permissions cleanup and unavailable fallback", func(t *testing.T) {
			srv, err := Start(t.Context(), Config{ToolID: "abc123"})
			require.NoError(t, err)

			addr := srv.Addr()
			require.True(t, strings.HasPrefix(addr, "unix:"), "expected unix addr, got %q", addr)
			sockPath := strings.TrimPrefix(addr, "unix:")
			sockDir := filepath.Dir(sockPath)
			sockInfo, err := os.Stat(sockPath)
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0o600), sockInfo.Mode().Perm())
			dirInfo, err := os.Stat(sockDir)
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0o700), dirInfo.Mode().Perm())

			client, err := NewClient(addr, srv.Token())
			require.NoError(t, err)
			id, err := client.ToolID(t.Context())
			require.NoError(t, err)
			assert.Equal(t, "abc123", id)

			require.NoError(t, srv.Close(t.Context()))
			_, err = os.Stat(sockPath)
			assert.True(t, os.IsNotExist(err))
			_, err = os.Stat(sockDir)
			assert.True(t, os.IsNotExist(err))

			_, err = client.ToolID(t.Context())
			require.ErrorIs(t, err, ErrUnavailable)
			_, err = client.CompileLookup(t.Context(), "net/http")
			require.ErrorIs(t, err, ErrUnavailable)
			_, err = client.ResolveExports(t.Context(), ResolveExportRequest{Imports: []string{"fmt"}})
			require.ErrorIs(t, err, ErrUnavailable)
		})
	}

	t.Run("tcp bearer auth and body limit", func(t *testing.T) {
		t.Setenv(util.EnvOtelcBuildServer, "")
		t.Setenv(util.EnvOtelcBuildServerAuth, "")
		assert.Nil(t, ClientFromEnv())

		srv, err := Start(t.Context(), Config{ToolID: "tcp999", UseTCP: true})
		require.NoError(t, err)
		assert.Equal(t, 30*time.Second, srv.httpSrv.ReadTimeout)
		assert.Equal(t, 5*time.Second, srv.httpSrv.ReadHeaderTimeout)
		t.Cleanup(func() { _ = srv.Close(context.Background()) })

		addr := srv.Addr()
		require.True(t, strings.HasPrefix(addr, "tcp:"))
		require.NotEmpty(t, srv.Token())

		baseURL := "http://" + strings.TrimPrefix(addr, "tcp:")
		httpClient := &http.Client{Transport: &http.Transport{Proxy: nil}}

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/v1/tool-id", nil)
		require.NoError(t, err)
		resp, err := httpClient.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)

		badClient, err := NewClient(addr, "wrong-token")
		require.NoError(t, err)
		_, err = badClient.ToolID(t.Context())
		require.ErrorContains(t, err, "status 401")
		require.NotErrorIs(t, err, ErrUnavailable)

		oversized := append([]byte(`{"imports":["`), bytes.Repeat([]byte("a"), maxResolveRequestBytes+1024)...)
		oversized = append(oversized, []byte(`"]}`)...)
		bigReq, err := http.NewRequestWithContext(
			t.Context(), http.MethodPost, baseURL+"/v1/resolve-export", bytes.NewReader(oversized),
		)
		require.NoError(t, err)
		bigReq.Header.Set("Authorization", "Bearer "+srv.Token())
		bigReq.Header.Set("Content-Type", "application/json")
		bigResp, err := httpClient.Do(bigReq)
		require.NoError(t, err)
		_ = bigResp.Body.Close()
		assert.Equal(t, http.StatusRequestEntityTooLarge, bigResp.StatusCode)

		client, err := NewClient(addr, srv.Token())
		require.NoError(t, err)
		id, err := client.ToolID(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "tcp999", id)
	})
}

func TestServerToolIDAndCompileLookup(t *testing.T) {
	srv, err := Start(t.Context(), Config{
		ToolID:      "deadbeef01234567",
		RuleSets:    testRuleSets(),
		ImportNames: map[string]string{"example.com/hook/a": "hooka"},
		PGOProfile:  "/tmp/default.pgo",
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close(context.Background()) })

	client, err := NewClient(srv.Addr(), srv.Token())
	require.NoError(t, err)

	unmatched, err := client.CompileLookup(t.Context(), "net/http")
	require.NoError(t, err)
	assert.False(t, unmatched.Matched)
	assert.Empty(t, unmatched.RuleSets)

	matched, err := client.CompileLookup(t.Context(), "example.com/app")
	require.NoError(t, err)
	assert.True(t, matched.Matched)
	require.Len(t, matched.RuleSets, 1)
	assert.Equal(t, map[string]string{"example.com/hook/a": "hooka"}, matched.ImportNames)
	assert.True(t, matched.BuildUsesIgnoreDirective)
	assert.Equal(t, "/tmp/default.pgo", matched.PGOProfile)

	matchedLib, err := client.CompileLookup(t.Context(), "example.com/lib")
	require.NoError(t, err)
	assert.True(t, matchedLib.Matched)
	assert.True(t, matchedLib.BuildUsesIgnoreDirective)

	t.Run("PackageImportNames scopes each package response", func(t *testing.T) {
		scopedSrv, startErr := Start(t.Context(), Config{
			ToolID:      "scoped-id",
			RuleSets:    testRuleSets(),
			ImportNames: map[string]string{"example.com/fallback": "fallback"},
			PackageImportNames: map[string]map[string]string{
				"example.com/app": {"example.com/hook/a": "hooka"},
			},
		})
		require.NoError(t, startErr)
		t.Cleanup(func() { _ = scopedSrv.Close(context.Background()) })

		scopedClient, clientErr := NewClient(scopedSrv.Addr(), scopedSrv.Token())
		require.NoError(t, clientErr)

		appResp, appErr := scopedClient.CompileLookup(t.Context(), "example.com/app")
		require.NoError(t, appErr)
		assert.Equal(t, map[string]string{"example.com/hook/a": "hooka"}, appResp.ImportNames)

		libResp, libErr := scopedClient.CompileLookup(t.Context(), "example.com/lib")
		require.NoError(t, libErr)
		assert.Equal(t, map[string]string{"example.com/fallback": "fallback"}, libResp.ImportNames)
	})
}

func TestServerResolveExportNoDeadlockOnNestedCallback(t *testing.T) {
	var client *Client
	var nestedDone atomic.Bool

	srv, err := Start(t.Context(), Config{
		ToolID:   "nodeadlock",
		RuleSets: testRuleSets(),
		ResolveBatch: func(
			ctx context.Context,
			importPaths, _ []string,
			_ ...string,
		) (map[string]map[string]string, map[string]error, error) {
			id, err := client.ToolID(ctx)
			if err != nil || id != "nodeadlock" {
				return nil, nil, fmt.Errorf("tool-id failed: id=%q err=%w", id, err)
			}
			comp, err := client.CompileLookup(ctx, "example.com/app")
			if err != nil || !comp.Matched {
				return nil, nil, fmt.Errorf("compile lookup failed: err=%w", err)
			}
			nestedResp, err := client.ResolveExports(ctx, ResolveExportRequest{
				Imports: []string{"example.com/nested/dep"},
				Nested:  true,
			})
			if err != nil || nestedResp.Closures["example.com/nested/dep"]["example.com/nested/dep"] == "" {
				return nil, nil, fmt.Errorf("nested resolve failed: err=%w", err)
			}
			nestedDone.Store(true)
			return fakeClosures(importPaths), nil, nil
		},
		ResolveSingle: func(_ context.Context, imp string, _ []string, _ ...string) (map[string]string, error) {
			return fakeSingleClosure(imp), nil
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close(context.Background()) })

	client, err = NewClient(srv.Addr(), srv.Token())
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	resp, err := client.ResolveExports(ctx, ResolveExportRequest{Imports: []string{"example.com/hook/a"}})
	require.NoError(t, err)
	assert.True(t, nestedDone.Load())
	assert.Equal(t, fakeSingleClosure("example.com/hook/a"), resp.Closures["example.com/hook/a"])
}

func TestResolveExportsDST(t *testing.T) {
	t.Run("batch coalescing and cache hits", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var batchCalls atomic.Int32
			var lastBatch []string
			sets := testRuleSets()
			sets[1].ModulePath = sets[0].ModulePath
			gate := make(chan struct{})

			srv, err := newServer(Config{
				RuleSets: sets,
				ResolveBatch: func(
					_ context.Context,
					importPaths, _ []string,
					_ ...string,
				) (map[string]map[string]string, map[string]error, error) {
					batchCalls.Add(1)
					lastBatch = slices.Clone(importPaths)
					<-gate
					return fakeClosures(importPaths), nil, nil
				},
			})
			require.NoError(t, err)

			targets := []string{
				"example.com/hook/a", "example.com/hook/b", "example.com/hook/c",
				"example.com/hook/a", "example.com/hook/b", "example.com/hook/c",
			}
			results := make([]*ResolveExportResponse, len(targets))
			errs := make([]error, len(targets))

			var wg sync.WaitGroup
			for i, imp := range targets {
				wg.Go(func() {
					results[i], errs[i] = srv.resolveExports(t.Context(), ResolveExportRequest{
						Package: "example.com/app",
						Imports: []string{imp},
						UsePGO:  true,
					})
				})
			}

			synctest.Wait()
			assert.Equal(t, int32(1), batchCalls.Load())
			close(gate)
			wg.Wait()

			assert.Equal(t, int32(1), batchCalls.Load())
			assert.Equal(t, []string{"example.com/hook/a", "example.com/hook/b", "example.com/hook/c"}, lastBatch)
			for i, imp := range targets {
				require.NoError(t, errs[i])
				assert.Equal(t, fakeSingleClosure(imp), results[i].Closures[imp])
			}

			cached, err := srv.resolveExports(t.Context(), ResolveExportRequest{
				Imports: []string{"example.com/hook/a"},
				UsePGO:  true,
			})
			require.NoError(t, err)
			assert.Equal(t, 1, cached.CacheHits)
			assert.Equal(t, 0, cached.GoListCalls)
		})
	})

	t.Run("owner cancel wakes waiter to retry without poisoning cache", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var singleCalls atomic.Int32
			srv, err := newServer(Config{
				ResolveSingle: func(ctx context.Context, imp string, _ []string, _ ...string) (map[string]string, error) {
					if singleCalls.Add(1) == 1 {
						<-ctx.Done()
						return nil, ctx.Err()
					}
					return fakeSingleClosure(imp), nil
				},
			})
			require.NoError(t, err)

			ownerCtx, cancelOwner := context.WithCancel(t.Context())
			var ownerErr, waiterErr error
			var waiterResp *ResolveExportResponse
			var wg sync.WaitGroup

			wg.Go(func() {
				_, ownerErr = srv.resolveExports(ownerCtx, ResolveExportRequest{
					Imports: []string{"example.com/retry/pkg"},
				})
			})
			synctest.Wait()

			wg.Go(func() {
				waiterResp, waiterErr = srv.resolveExports(t.Context(), ResolveExportRequest{
					Imports: []string{"example.com/retry/pkg"},
				})
			})
			synctest.Wait()

			cancelOwner()
			wg.Wait()

			require.ErrorIs(t, ownerErr, context.Canceled)
			require.NoError(t, waiterErr)
			assert.Equal(t, fakeSingleClosure("example.com/retry/pkg"), waiterResp.Closures["example.com/retry/pkg"])
			assert.Empty(t, waiterResp.Failed)
			assert.Equal(t, 0, waiterResp.CacheHits)
			assert.Equal(t, 1, waiterResp.GoListCalls)
			assert.Equal(t, int32(2), singleCalls.Load())
		})
	})

	t.Run("waiter cancel unblocks immediately while owner finishes and caches", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			gate := make(chan struct{})
			srv, err := newServer(Config{
				ResolveSingle: func(_ context.Context, imp string, _ []string, _ ...string) (map[string]string, error) {
					<-gate
					return fakeSingleClosure(imp), nil
				},
			})
			require.NoError(t, err)

			waiterCtx, cancelWaiter := context.WithCancel(t.Context())
			var ownerErr, waiterErr error
			var ownerResp *ResolveExportResponse
			var wg sync.WaitGroup

			wg.Go(func() {
				ownerResp, ownerErr = srv.resolveExports(t.Context(), ResolveExportRequest{
					Imports: []string{"example.com/slow/pkg"},
				})
			})
			synctest.Wait()

			wg.Go(func() {
				_, waiterErr = srv.resolveExports(waiterCtx, ResolveExportRequest{
					Imports: []string{"example.com/slow/pkg"},
				})
			})
			synctest.Wait()

			cancelWaiter()
			synctest.Wait()
			require.ErrorIs(t, waiterErr, context.Canceled)

			close(gate)
			wg.Wait()

			require.NoError(t, ownerErr)
			assert.Equal(t, fakeSingleClosure("example.com/slow/pkg"), ownerResp.Closures["example.com/slow/pkg"])

			cached, err := srv.resolveExports(t.Context(), ResolveExportRequest{
				Imports: []string{"example.com/slow/pkg"},
			})
			require.NoError(t, err)
			assert.Equal(t, 1, cached.CacheHits)
			assert.Equal(t, 0, cached.GoListCalls)
		})
	})

	t.Run("resolver panic cleans up inflight entry and wakes blocked waiter", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			gate := make(chan struct{})
			var calls atomic.Int32
			srv, err := newServer(Config{
				ResolveSingle: func(_ context.Context, imp string, _ []string, _ ...string) (map[string]string, error) {
					if calls.Add(1) == 1 {
						<-gate
						panic("simulated resolver panic")
					}
					return fakeSingleClosure(imp), nil
				},
			})
			require.NoError(t, err)

			var panicked atomic.Bool
			var waiterResp *ResolveExportResponse
			var waiterErr error
			var wg sync.WaitGroup

			wg.Go(func() {
				defer func() {
					if recover() != nil {
						panicked.Store(true)
					}
				}()
				_, _ = srv.resolveExports(t.Context(), ResolveExportRequest{
					Imports: []string{"example.com/panic/pkg"},
				})
			})
			synctest.Wait()

			wg.Go(func() {
				waiterResp, waiterErr = srv.resolveExports(t.Context(), ResolveExportRequest{
					Imports: []string{"example.com/panic/pkg"},
				})
			})
			synctest.Wait()

			close(gate)
			wg.Wait()

			assert.True(t, panicked.Load())
			require.NoError(t, waiterErr)
			assert.Equal(t, fakeSingleClosure("example.com/panic/pkg"), waiterResp.Closures["example.com/panic/pkg"])
			assert.Empty(t, srv.singleInflight)
		})
	})
}

func TestResolveExportsProperty_Invariants(t *testing.T) {
	const numSeeds = 32

	for seed := range uint64(numSeeds) {
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				runPropertyScenario(t, seed)
			})
		})
	}
}

type propertyScenario struct {
	allImports      []string
	poisonSet       map[string]bool
	flakyImp        string
	pgoModes        []bool
	srv             *Server
	plans           []callerPlan
	transientBatch  error
	transientSingle error
}

type callerPlan struct {
	req         ResolveExportRequest
	cancelAfter time.Duration
}

func buildPropertyRuleSets(allImports []string) []*rule.InstRuleSet {
	rsetA := rule.NewInstRuleSet("example.com/pkgA")
	rsetB := rule.NewInstRuleSet("example.com/pkgB")
	impsA := make(map[string]string)
	impsB := make(map[string]string)
	for i, imp := range allImports {
		alias := fmt.Sprintf("h%d", i)
		if i%2 == 0 {
			impsA[alias] = imp
		} else {
			impsB[alias] = imp
		}
	}
	rsetA.AddFuncRule(absTestPath("src", "a.go"), &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "ra", Imports: impsA}, Func: "A",
	})
	rsetB.AddFuncRule(absTestPath("src", "b.go"), &rule.InstFuncRule{
		InstBaseRule: rule.InstBaseRule{Name: "rb", Imports: impsB}, Func: "B",
	})
	return []*rule.InstRuleSet{rsetA, rsetB}
}

func buildCallerPlans(rng *rand.Rand, allImports []string, pgoModes []bool) []callerPlan {
	pkgs := []string{"example.com/pkgA", "example.com/pkgB", ""}
	numCallers := 6 + rng.IntN(7)
	plans := make([]callerPlan, numCallers)
	for i := range numCallers {
		count := 1 + rng.IntN(min(3, len(allImports)))
		picked := make([]string, 0, count)
		for range count {
			imp := allImports[rng.IntN(len(allImports))]
			if !slices.Contains(picked, imp) {
				picked = append(picked, imp)
			}
		}
		var cancelAfter time.Duration
		if rng.IntN(4) == 0 {
			cancelAfter = time.Duration(1+rng.IntN(4)) * time.Millisecond
		}
		plans[i] = callerPlan{
			req: ResolveExportRequest{
				Package: pkgs[rng.IntN(len(pkgs))],
				Imports: picked,
				UsePGO:  pgoModes[rng.IntN(len(pgoModes))],
				Nested:  rng.IntN(5) == 0,
			},
			cancelAfter: cancelAfter,
		}
	}
	return plans
}

func buildPropertyScenario(t *testing.T, seed uint64) *propertyScenario {
	t.Helper()
	rng := rand.New(rand.NewPCG(seed+1, seed*31+7))

	numImports := 3 + rng.IntN(5)
	allImports := make([]string, numImports)
	for i := range numImports {
		allImports[i] = fmt.Sprintf("example.com/hook/p%d", i)
	}

	poisonSet := make(map[string]bool)
	for range rng.IntN(3) {
		poisonSet[allImports[rng.IntN(numImports)]] = true
	}
	var flakyImp string
	if rng.IntN(2) == 1 {
		for _, imp := range allImports {
			if !poisonSet[imp] {
				flakyImp = imp
				break
			}
		}
	}
	var flakyFailedOnce atomic.Bool
	transientBatch := errors.New("transient batch io error")
	transientSingle := errors.New("transient single io error")

	srv, err := newServer(Config{
		RuleSets:   buildPropertyRuleSets(allImports),
		PGOProfile: "/tmp/test.pgo",
		ResolveBatch: func(
			ctx context.Context,
			importPaths, _ []string,
			_ ...string,
		) (map[string]map[string]string, map[string]error, error) {
			if sleepErr := sleepVirtual(ctx, time.Duration(1+len(importPaths))*time.Millisecond); sleepErr != nil {
				return nil, nil, sleepErr
			}
			for _, imp := range importPaths {
				if poisonSet[imp] {
					return nil, nil, errors.New("no required module provides package " + imp)
				}
			}
			if flakyImp != "" && slices.Contains(importPaths, flakyImp) && flakyFailedOnce.CompareAndSwap(false, true) {
				return nil, nil, transientBatch
			}
			return fakeClosures(importPaths), nil, nil
		},
		ResolveSingle: func(ctx context.Context, imp string, _ []string, _ ...string) (map[string]string, error) {
			if sleepErr := sleepVirtual(ctx, 2*time.Millisecond); sleepErr != nil {
				return nil, sleepErr
			}
			if poisonSet[imp] {
				return nil, errors.New("no required module provides package " + imp)
			}
			if imp == flakyImp && flakyFailedOnce.CompareAndSwap(false, true) {
				return nil, transientSingle
			}
			return fakeSingleClosure(imp), nil
		},
	})
	require.NoError(t, err)

	pgoModes := []bool{false, true}
	return &propertyScenario{
		allImports:      allImports,
		transientBatch:  transientBatch,
		transientSingle: transientSingle,
		poisonSet:       poisonSet,
		flakyImp:        flakyImp,
		pgoModes:        pgoModes,
		srv:             srv,
		plans:           buildCallerPlans(rng, allImports, pgoModes),
	}
}

func runPropertyScenario(t *testing.T, seed uint64) {
	t.Helper()
	sc := buildPropertyScenario(t, seed)

	var wg sync.WaitGroup
	for _, plan := range sc.plans {
		wg.Go(func() {
			runPropertyCaller(t, seed, sc, plan)
		})
	}
	wg.Wait()
	synctest.Wait()

	assertPropertyPostConditions(t, seed, sc)
}

func runPropertyCaller(t *testing.T, seed uint64, sc *propertyScenario, plan callerPlan) {
	t.Helper()
	ctx := t.Context()
	if plan.cancelAfter > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, plan.cancelAfter)
		defer cancel()
	}
	resp, resolveErr := sc.srv.resolveExports(ctx, plan.req)
	if plan.cancelAfter > 0 && errors.Is(resolveErr, context.DeadlineExceeded) {
		return
	}
	if errors.Is(resolveErr, sc.transientBatch) || errors.Is(resolveErr, sc.transientSingle) {
		assert.Nil(t, resp)
		return
	}
	if ok := assert.NoError(t, resolveErr, "seed=%d req=%+v", seed, plan.req); !ok {
		return
	}
	for _, imp := range plan.req.Imports {
		if sc.poisonSet[imp] {
			assert.Contains(t, resp.Failed[imp], "no required module", "seed=%d imp=%s", seed, imp)
			continue
		}
		assert.Equal(t, fakeSingleClosure(imp), resp.Closures[imp], "seed=%d imp=%s", seed, imp)
		assert.Empty(t, resp.Failed[imp], "seed=%d imp=%s", seed, imp)
	}
}

func assertPropertyPostConditions(t *testing.T, seed uint64, sc *propertyScenario) {
	t.Helper()
	sc.srv.exportMu.Lock()
	assert.Empty(t, sc.srv.batchInflight, "seed=%d", seed)
	assert.Empty(t, sc.srv.singleInflight, "seed=%d", seed)
	for _, byImp := range sc.srv.exportCache {
		for imp, entry := range byImp {
			if entry.failed {
				assert.True(t, sc.poisonSet[imp], "seed=%d non-poison %s cached as failed: %s", seed, imp, entry.errMsg)
			}
		}
	}
	sc.srv.exportMu.Unlock()

	for _, usePGO := range sc.pgoModes {
		for _, imp := range sc.allImports {
			resp, resolveErr := sc.srv.resolveExports(t.Context(), ResolveExportRequest{
				Imports: []string{imp},
				UsePGO:  usePGO,
			})
			require.NoError(t, resolveErr, "seed=%d imp=%s", seed, imp)
			if sc.poisonSet[imp] {
				assert.Contains(t, resp.Failed[imp], "no required module", "seed=%d imp=%s", seed, imp)
				again, againErr := sc.srv.resolveExports(t.Context(), ResolveExportRequest{
					Imports: []string{imp},
					UsePGO:  usePGO,
				})
				require.NoError(t, againErr)
				assert.Equal(t, 1, again.CacheHits, "seed=%d poison %s should be memoized", seed, imp)
				assert.Equal(t, 0, again.GoListCalls, "seed=%d poison %s should not re-run go list", seed, imp)
			} else {
				assert.Equal(t, fakeSingleClosure(imp), resp.Closures[imp], "seed=%d imp=%s", seed, imp)
				assert.Empty(t, resp.Failed[imp], "seed=%d imp=%s", seed, imp)
			}
		}
	}
}

func sleepVirtual(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestClientFromEnvInvocationDirBinding(t *testing.T) {
	invDir := filepath.Join(t.TempDir(), "inv-a")
	otherDir := filepath.Join(t.TempDir(), "inv-b")

	srv, err := Start(t.Context(), Config{
		ToolID:        "dir-bound",
		InvocationDir: invDir + string(filepath.Separator) + ".",
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close(context.Background()) })

	wantDirEnv := util.EnvOtelcBuildServerDir + "=" + filepath.Clean(invDir)
	assert.Contains(t, srv.Env(), wantDirEnv)

	t.Setenv(util.EnvOtelcBuildServer, srv.Addr())
	t.Setenv(util.EnvOtelcBuildServerAuth, srv.Token())
	t.Setenv(util.EnvOtelcBuildServerDir, invDir)

	t.Setenv(util.EnvOtelcInvocationDir, invDir+string(filepath.Separator)+".")
	client := ClientFromEnv()
	require.NotNil(t, client)
	id, err := client.ToolID(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "dir-bound", id)

	t.Setenv(util.EnvOtelcInvocationDir, otherDir)
	assert.Nil(t, ClientFromEnv(), "client must ignore server bound to a different invocation directory")
}

func TestServerConfigMemoAndHelpers(t *testing.T) {
	t.Run("LoadConfigFromDisk reads artifacts and rejects corrupt matched.json", func(t *testing.T) {
		workDir := t.TempDir()
		t.Setenv(util.EnvOtelcWorkDir, workDir)
		t.Setenv(util.EnvOtelcInvocationDir, "")
		require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))

		_, err := LoadConfigFromDisk("tid")
		require.Error(t, err)

		require.NoError(t, os.WriteFile(util.GetMatchedRuleFile(), []byte("bad json"), 0o644))
		_, err = LoadConfigFromDisk("tid")
		require.Error(t, err)

		sets := testRuleSets()
		matchedBytes, err := json.Marshal(sets)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(util.GetMatchedRuleFile(), matchedBytes, 0o644))

		cfg, err := LoadConfigFromDisk("tid")
		require.NoError(t, err)
		assert.Equal(t, "tid", cfg.ToolID)
		assert.Len(t, cfg.RuleSets, 2)
		assert.Empty(t, cfg.ImportNames)
		assert.Empty(t, cfg.PGOProfile)

		require.NoError(t, os.WriteFile(util.GetImportNamesFile(), []byte(`{"net/http":"http"}`), 0o644))
		require.NoError(t, os.WriteFile(util.GetPGOProfileFile(), []byte("/tmp/default.pgo"), 0o644))
		cfg, err = LoadConfigFromDisk("tid2")
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"net/http": "http"}, cfg.ImportNames)
		assert.Equal(t, "/tmp/default.pgo", cfg.PGOProfile)
		assert.True(t, cfg.UseSessionMemo)

		require.NoError(t, os.WriteFile(util.GetImportNamesFile(), []byte("not json"), 0o644))
		_, err = LoadConfigFromDisk("tid2")
		require.Error(t, err)
	})

	t.Run("LoadConfigFromDisk uses verified compileindex scoped import names", func(t *testing.T) {
		workDir := t.TempDir()
		t.Setenv(util.EnvOtelcWorkDir, workDir)
		t.Setenv(util.EnvOtelcInvocationDir, "")
		require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))

		sets := testRuleSets()
		matchedBytes, err := json.Marshal(sets)
		require.NoError(t, err)
		fullNamesBytes := []byte(`{"example.com/hook/a":"hooka","example.com/unrelated":"unrelated"}`)
		require.NoError(t, os.WriteFile(util.GetMatchedRuleFile(), matchedBytes, 0o600))
		require.NoError(t, os.WriteFile(util.GetImportNamesFile(), fullNamesBytes, 0o600))

		scoped := map[string]map[string]string{
			"example.com/app": {"example.com/hook/a": "hooka"},
			"example.com/lib": {},
		}
		require.NoError(t, compileindex.StoreFromArtifactsWithImports(matchedBytes, fullNamesBytes, sets, scoped))

		cfg, err := LoadConfigFromDisk("tid-scoped")
		require.NoError(t, err)
		assert.Nil(t, cfg.ImportNames)
		assert.Equal(t, scoped, cfg.PackageImportNames)

		// Corrupting import_names.json still fails via fallback decoding.
		require.NoError(t, os.WriteFile(util.GetImportNamesFile(), []byte("not json"), 0o600))
		_, err = LoadConfigFromDisk("tid-scoped")
		require.Error(t, err)
	})

	t.Run("parseFileRuleImports and SetResolveEnv", func(t *testing.T) {
		hookDir := t.TempDir()
		require.NoError(t, os.WriteFile(
			filepath.Join(hookDir, "extra.go"),
			[]byte("package extra\n\nimport (\n\t\"C\"\n\t\"unsafe\"\n\t\"example.com/file/dep\"\n)\n"),
			0o644,
		))
		rs := rule.NewInstRuleSet("example.com/target")
		rs.AddFileRule(&rule.InstFileRule{
			InstBaseRule: rule.InstBaseRule{
				Name:    "add-extra",
				Imports: map[string]string{"f": "example.com/file/explicit"},
			},
			Path:         "example.com/hooks",
			ResolvedPath: hookDir,
			File:         "extra.go",
		})
		srv, err := newServer(Config{RuleSets: []*rule.InstRuleSet{rs}})
		require.NoError(t, err)
		assert.Equal(
			t,
			[]string{"example.com/file/dep", "example.com/file/explicit"},
			srv.knownRuleImportsByPkg["example.com/target"],
		)

		srv.SetResolveEnv([]string{"A=1", util.EnvOtelcNestedResolving + "=old"})
		env := srv.resolveEnvWithChain("pkg>dep")
		assert.Contains(t, env, "A=1")
		assert.Contains(t, env, util.EnvOtelcNestedResolving+"=pkg>dep")
		assert.NotContains(t, env, util.EnvOtelcNestedResolving+"=old")
	})

	t.Run("UseSessionMemo reads and writes memo across servers", func(t *testing.T) {
		workDir := t.TempDir()
		sessDir := t.TempDir()
		t.Setenv(util.EnvOtelcWorkDir, workDir)
		t.Setenv(util.EnvOtelcInvocationDir, "")
		t.Setenv(util.EnvOtelcSessionDir, sessDir)
		require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
		require.NoError(t, os.WriteFile(util.GetSetupGenerationFile(), []byte("gen1"), 0o644))
		require.NoError(t, os.WriteFile(util.GetResolutionScopeFile(), []byte("scope1 gen1"), 0o644))

		archiveA := filepath.Join(t.TempDir(), "a.a")
		require.NoError(t, os.WriteFile(archiveA, []byte("pkg"), 0o644))
		memo := session.Open(nil)
		require.NotNil(t, memo)

		srv1, err := newServer(Config{
			RuleSets:       testRuleSets(),
			UseSessionMemo: true,
			ResolveBatch: func(
				_ context.Context,
				_, _ []string,
				_ ...string,
			) (map[string]map[string]string, map[string]error, error) {
				closures := map[string]map[string]string{
					"example.com/hook/a": {"example.com/hook/a": archiveA},
				}
				failed := map[string]error{
					"example.com/hook/c": errors.New("no required module provides package example.com/hook/c"),
				}
				return closures, failed, nil
			},
		})
		require.NoError(t, err)

		resp1, err := srv1.resolveExports(t.Context(), ResolveExportRequest{Imports: []string{"example.com/hook/a"}})
		require.NoError(t, err)
		assert.Equal(t, archiveA, resp1.Closures["example.com/hook/a"]["example.com/hook/a"])

		var srv2Calls atomic.Int32
		srv2, err := newServer(Config{
			RuleSets:       testRuleSets(),
			UseSessionMemo: true,
			ResolveBatch: func(
				_ context.Context,
				_, _ []string,
				_ ...string,
			) (map[string]map[string]string, map[string]error, error) {
				srv2Calls.Add(1)
				return nil, nil, errors.New("should not resolve on memo hit")
			},
		})
		require.NoError(t, err)

		resp2, err := srv2.resolveExports(
			t.Context(),
			ResolveExportRequest{Imports: []string{"example.com/hook/a", "example.com/hook/c"}},
		)
		require.NoError(t, err)
		assert.Equal(t, int32(0), srv2Calls.Load())
		assert.Equal(t, 2, resp2.CacheHits)
		assert.Equal(t, archiveA, resp2.Closures["example.com/hook/a"]["example.com/hook/a"])
		assert.Contains(t, resp2.Failed["example.com/hook/c"], "no required module")
	})

	t.Run("NewClient rejects malformed addresses and server rejects bad JSON", func(t *testing.T) {
		for _, bad := range []string{"unix:", "tcp:", "http://localhost:1234"} {
			_, err := NewClient(bad, "")
			require.ErrorIs(t, err, ErrUnavailable)
		}

		srv, err := Start(t.Context(), Config{ToolID: "badjson", UseTCP: true})
		require.NoError(t, err)
		t.Cleanup(func() { _ = srv.Close(context.Background()) })

		rawURL := "http://" + strings.TrimPrefix(srv.Addr(), "tcp:") + "/v1/resolve-export"
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, rawURL, strings.NewReader("{bad"))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+srv.Token())
		resp, err := (&http.Client{Transport: &http.Transport{Proxy: nil}}).Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	})

	t.Run("defaultSingleResolver resolves stdlib and reports missing package", func(t *testing.T) {
		closure, err := defaultSingleResolver(t.Context(), "fmt", nil)
		require.NoError(t, err)
		assert.NotEmpty(t, closure["fmt"])

		_, err = defaultSingleResolver(t.Context(), "example.com/does-not-exist-pkg-xyz", nil)
		require.Error(t, err)
	})

	t.Run("listen handles custom unix socket, long TMPDIR, and TCP fallback", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix sockets are unix-only")
		}
		sockDir, err := createPrivateSocketDir()
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		customSock := filepath.Join(sockDir, "c.sock")
		srv, err := Start(t.Context(), Config{ToolID: "custom-uds", SocketPath: customSock})
		require.NoError(t, err)
		assert.Equal(t, "unix:"+customSock, srv.Addr())
		require.NoError(t, srv.Close(t.Context()))

		missingSock := filepath.Join(t.TempDir(), "no-such-dir", "s.sock")
		fbSrv, err := Start(t.Context(), Config{ToolID: "tcp-fallback", SocketPath: missingSock})
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(fbSrv.Addr(), "tcp:"))
		require.NoError(t, fbSrv.Close(t.Context()))

		longDir := filepath.Join(t.TempDir(), strings.Repeat("a", 95))
		require.NoError(t, os.MkdirAll(longDir, 0o755))
		t.Setenv("TMPDIR", longDir)
		shortDir, err := createPrivateSocketDir()
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.RemoveAll(shortDir) })
		assert.LessOrEqual(t, len(filepath.Join(shortDir, "s.sock")), maxUnixSocketPath)
	})
}

func BenchmarkBuildServerCompileLookup(b *testing.B) {
	srv, err := Start(b.Context(), Config{
		ToolID:      "bench",
		RuleSets:    testRuleSets(),
		ImportNames: map[string]string{"example.com/hook/a": "hooka"},
	})
	require.NoError(b, err)
	b.Cleanup(func() { _ = srv.Close(context.Background()) })

	client, err := NewClient(srv.Addr(), srv.Token())
	require.NoError(b, err)
	ctx := b.Context()

	b.Run("unmatched", func(b *testing.B) {
		for b.Loop() {
			resp, lookupErr := client.CompileLookup(ctx, "net/http")
			if lookupErr != nil || resp.Matched {
				b.Fatalf("unexpected result: resp=%v err=%v", resp, lookupErr)
			}
		}
	})

	b.Run("matched", func(b *testing.B) {
		for b.Loop() {
			resp, lookupErr := client.CompileLookup(ctx, "example.com/app")
			if lookupErr != nil || !resp.Matched {
				b.Fatalf("unexpected result: resp=%v err=%v", resp, lookupErr)
			}
		}
	})

	largeNames := make(map[string]string, 2000)
	for i := range 2000 {
		largeNames[fmt.Sprintf("example.com/dep/%d", i)] = fmt.Sprintf("dep%d", i)
	}
	b.Run("matched_large_full_import_names", func(b *testing.B) {
		fullSrv, fullErr := Start(ctx, Config{
			ToolID:      "bench-full",
			RuleSets:    testRuleSets(),
			ImportNames: largeNames,
		})
		require.NoError(b, fullErr)
		b.Cleanup(func() { _ = fullSrv.Close(context.WithoutCancel(ctx)) })
		fullClient, clientErr := NewClient(fullSrv.Addr(), fullSrv.Token())
		require.NoError(b, clientErr)
		for b.Loop() {
			resp, lookupErr := fullClient.CompileLookup(ctx, "example.com/app")
			if lookupErr != nil || !resp.Matched {
				b.Fatalf("unexpected result: resp=%v err=%v", resp, lookupErr)
			}
		}
	})
	b.Run("matched_large_scoped_import_names", func(b *testing.B) {
		scopedSrv, scopedErr := Start(ctx, Config{
			ToolID:      "bench-scoped",
			RuleSets:    testRuleSets(),
			ImportNames: largeNames,
			PackageImportNames: map[string]map[string]string{
				"example.com/app": {"example.com/dep/0": "dep0"},
			},
		})
		require.NoError(b, scopedErr)
		b.Cleanup(func() { _ = scopedSrv.Close(context.WithoutCancel(ctx)) })
		scopedClient, clientErr := NewClient(scopedSrv.Addr(), scopedSrv.Token())
		require.NoError(b, clientErr)
		for b.Loop() {
			resp, lookupErr := scopedClient.CompileLookup(ctx, "example.com/app")
			if lookupErr != nil || !resp.Matched {
				b.Fatalf("unexpected result: resp=%v err=%v", resp, lookupErr)
			}
		}
	})
}

func TestResolveExportsBatchLoadFailure(t *testing.T) {
	for _, split := range []bool{false, true} {
		t.Run(fmt.Sprintf("split=%t", split), func(t *testing.T) {
			t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
			t.Setenv(util.EnvOtelcInvocationDir, "")
			t.Setenv(util.EnvOtelcSessionDir, t.TempDir())
			require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
			require.NoError(t, os.WriteFile(util.GetResolutionScopeFile(), []byte("scope"), 0o600))
			const bad = "example.com/hook/missing"
			const good = "example.com/hook/good"
			loadErr := errors.New("no required module provides package " + bad)
			require.True(t, pkgload.IsLoadFailure(loadErr))
			set := rule.NewInstRuleSet("example.com/app")
			imports := map[string]string{"bad": bad}
			if split {
				imports["good"] = good
			}
			set.AddFuncRule(absTestPath("app.go"), &rule.InstFuncRule{
				InstBaseRule: rule.InstBaseRule{Imports: imports},
			})
			var batches [][]string
			singleCalls := 0
			srv, err := newServer(Config{
				RuleSets:       []*rule.InstRuleSet{set},
				UseSessionMemo: true,
				ResolveBatch: func(_ context.Context, paths, _ []string, _ ...string) (map[string]map[string]string, map[string]error, error) {
					batches = append(batches, slices.Clone(paths))
					if slices.Contains(paths, bad) {
						return nil, nil, loadErr
					}
					return fakeClosures(paths), nil, nil
				},
				ResolveSingle: func(_ context.Context, _ string, _ []string, _ ...string) (map[string]string, error) {
					singleCalls++
					return nil, loadErr
				},
			})
			require.NoError(t, err)
			req := ResolveExportRequest{Package: set.ModulePath, Imports: slices.Sorted(maps.Values(imports))}
			resp, err := srv.resolveExports(t.Context(), req)
			require.NoError(t, err)
			assert.Equal(t, loadErr.Error(), resp.Failed[bad])
			wantCalls := 1
			if split {
				wantCalls = 3
				assert.Equal(t, fakeSingleClosure(good), resp.Closures[good])
			}
			assert.Len(t, batches, wantCalls)
			assert.Equal(t, wantCalls, resp.GoListCalls)
			assert.Zero(t, singleCalls)
			assert.True(t, srv.exportCache[""][bad].failed)
			memo := session.Open(nil)
			require.NotNil(t, memo)
			_, failure, hit := memo.Lookup(bad, nil)
			assert.True(t, hit)
			assert.Equal(t, loadErr.Error(), failure)
			resp, err = srv.resolveExports(t.Context(), req)
			require.NoError(t, err)
			assert.Equal(t, loadErr.Error(), resp.Failed[bad])
			assert.Len(t, batches, wantCalls)
			assert.Zero(t, singleCalls)
			assert.Zero(t, resp.GoListCalls)
			assert.Equal(t, len(imports), resp.CacheHits)
		})
	}
}

func TestResolveBatchWithSplitDoesNotCacheErrors(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		t.Run(fmt.Sprintf("canceled=%t", canceled), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			loadErr := errors.New("loader I/O failure")
			if canceled {
				loadErr = errors.New("no required module provides package example.com/missing")
				cancel()
			}
			srv, err := newServer(
				Config{
					ResolveBatch: func(_ context.Context, _, _ []string, _ ...string) (map[string]map[string]string, map[string]error, error) {
						return nil, nil, loadErr
					},
				},
			)
			require.NoError(t, err)
			res := srv.resolveBatchWithSplit(ctx, []string{"example.com/missing"}, resolveCallParams{})
			require.ErrorIs(t, res.err, loadErr)
			assert.Empty(t, res.failed)
			assert.Equal(t, 1, res.calls)
			srv.finishBatchResolve("", "batch", make(chan struct{}), res, ctx.Err() == nil)
			assert.Empty(t, srv.exportCache)
		})
	}
}

func TestCollectRuleImportsByPkgBaseBuildFlags(t *testing.T) {
	t.Setenv("GOFLAGS", "")
	t.Setenv(util.EnvOtelcBuildFlags, "")
	dir := t.TempDir()
	require.NoError(
		t,
		os.WriteFile(
			filepath.Join(dir, "extra.go"),
			[]byte("//go:build customtag\n\npackage app\nimport _ \"example.com/tagged\"\n"),
			0o600,
		),
	)
	set := rule.NewInstRuleSet("example.com/app")
	set.AddFileRule(&rule.InstFileRule{Path: "example.com/hooks", ResolvedPath: dir, File: "extra.go"})
	for _, tagged := range []bool{false, true} {
		t.Run(fmt.Sprintf("tagged=%t", tagged), func(t *testing.T) {
			var flags []string
			if tagged {
				flags = []string{"-tags=customtag"}
			}
			srv, err := newServer(Config{RuleSets: []*rule.InstRuleSet{set}, BaseBuildFlags: flags})
			require.NoError(t, err)
			assert.Equal(t, tagged, slices.Contains(srv.knownRuleImportsByPkg[set.ModulePath], "example.com/tagged"))
			_, included := srv.knownRuleImportSet["example.com/tagged"]
			assert.Equal(t, tagged, included)
		})
	}
}

func TestNewClientInvalidAddressesConcurrent(t *testing.T) {
	var wg sync.WaitGroup
	for range 20 {
		for _, addr := range []string{"unix:", "tcp:", "invalid"} {
			wg.Go(func() {
				client, err := NewClient(addr, "")
				assert.Nil(t, client)
				assert.ErrorIs(t, err, ErrUnavailable)
			})
		}
	}
	wg.Wait()
}

func TestResolveExportsWaiterCacheHits(t *testing.T) {
	for _, batch := range []bool{false, true} {
		t.Run(fmt.Sprintf("batch=%t", batch), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				gate := make(chan struct{})
				cfg := Config{
					ResolveSingle: func(_ context.Context, imp string, _ []string, _ ...string) (map[string]string, error) {
						<-gate
						return fakeSingleClosure(imp), nil
					},
					ResolveBatch: func(_ context.Context, paths, _ []string, _ ...string) (map[string]map[string]string, map[string]error, error) {
						<-gate
						return fakeClosures(paths), nil, nil
					},
				}
				if batch {
					cfg.RuleSets = testRuleSets()
				}
				srv, err := newServer(cfg)
				require.NoError(t, err)
				req := ResolveExportRequest{Imports: []string{"example.com/hook/a"}}
				var wg sync.WaitGroup
				var owner *ResolveExportResponse
				var ownerErr error
				wg.Go(func() { owner, ownerErr = srv.resolveExports(t.Context(), req) })
				synctest.Wait()
				var waiter *ResolveExportResponse
				var waiterErr error
				wg.Go(func() { waiter, waiterErr = srv.resolveExports(t.Context(), req) })
				synctest.Wait()
				close(gate)
				wg.Wait()
				require.NoError(t, ownerErr)
				require.NotNil(t, owner)
				assert.Positive(t, owner.GoListCalls)
				assert.Zero(t, owner.CacheHits)
				require.NoError(t, waiterErr)
				require.NotNil(t, waiter)
				assert.Positive(t, waiter.CacheHits)
				assert.Zero(t, waiter.GoListCalls)
			})
		})
	}
}

func TestResolveBatchErrors(t *testing.T) {
	t.Run("failed batch can retry", func(t *testing.T) {
		var calls int
		srv, err := newServer(Config{
			ResolveBatch: func(_ context.Context, paths, _ []string, _ ...string) (map[string]map[string]string, map[string]error, error) {
				calls++
				if calls == 1 {
					return nil, nil, errors.New("loader I/O error")
				}
				return fakeClosures(paths), nil, nil
			},
		})
		require.NoError(t, err)
		_, err = srv.ensureBatchResolved(t.Context(), resolveCallParams{}, "", []string{"a"})
		require.ErrorContains(t, err, "loader I/O error")
		assert.Empty(t, srv.batchDone)
		_, err = srv.ensureBatchResolved(t.Context(), resolveCallParams{}, "", []string{"a"})
		require.NoError(t, err)
		assert.Equal(t, 2, calls)
		assert.Equal(t, fakeSingleClosure("a"), srv.exportCache[""]["a"].closure)
	})

	t.Run("split stops on fatal left error", func(t *testing.T) {
		leftErr := errors.New("left loader I/O error")
		rightErr := errors.New("right loader I/O error")
		srv, err := newServer(Config{
			ResolveBatch: func(_ context.Context, paths, _ []string, _ ...string) (map[string]map[string]string, map[string]error, error) {
				if len(paths) > 1 {
					return nil, nil, errors.New("no packages found")
				}
				if paths[0] == "a" {
					return nil, nil, leftErr
				}
				t.Error("right half must not run after a fatal left error")
				return nil, nil, rightErr
			},
		})
		require.NoError(t, err)
		res := srv.resolveBatchWithSplit(t.Context(), []string{"a", "b"}, resolveCallParams{})
		require.ErrorIs(t, res.err, leftErr)
		require.NotErrorIs(t, res.err, rightErr)
		assert.Equal(t, 2, res.calls)
	})

	t.Run("split preserves error beside successful half", func(t *testing.T) {
		loadErr := errors.New("loader I/O error")
		srv, err := newServer(Config{
			ResolveBatch: func(_ context.Context, paths, _ []string, _ ...string) (map[string]map[string]string, map[string]error, error) {
				if len(paths) > 1 {
					return nil, nil, errors.New("no packages found")
				}
				if paths[0] == "a" {
					return fakeClosures(paths), nil, nil
				}
				return nil, nil, loadErr
			},
		})
		require.NoError(t, err)
		res := srv.resolveBatchWithSplit(t.Context(), []string{"a", "b"}, resolveCallParams{})
		require.ErrorIs(t, res.err, loadErr)
		assert.Equal(t, fakeSingleClosure("a"), res.closures["a"])
		assert.Equal(t, 3, res.calls)
		srv.finishBatchResolve("", "batch", make(chan struct{}), res, true)
		assert.Empty(t, srv.batchDone)
		assert.Empty(t, srv.exportCache)
	})

	t.Run("single loader error is not a missing package", func(t *testing.T) {
		loadErr := errors.New("loader I/O error")
		srv, err := newServer(Config{
			ResolveSingle: func(context.Context, string, []string, ...string) (map[string]string, error) {
				return nil, loadErr
			},
		})
		require.NoError(t, err)
		resp, err := srv.resolveExports(t.Context(), ResolveExportRequest{Imports: []string{"a"}})
		require.ErrorIs(t, err, loadErr)
		assert.Nil(t, resp)
		assert.Empty(t, srv.exportCache)
	})
}

func TestResolveExportsBatchPanicWakesWaiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		var calls atomic.Int32
		srv, err := newServer(Config{
			RuleSets: testRuleSets(),
			ResolveBatch: func(_ context.Context, paths, _ []string, _ ...string) (map[string]map[string]string, map[string]error, error) {
				if calls.Add(1) == 1 {
					<-gate
					panic("batch panic")
				}
				return fakeClosures(paths), nil, nil
			},
		})
		require.NoError(t, err)
		req := ResolveExportRequest{Imports: []string{"example.com/hook/a"}}
		var wg sync.WaitGroup
		var panicked atomic.Bool
		wg.Go(func() {
			defer func() { panicked.Store(recover() != nil) }()
			_, _ = srv.resolveExports(t.Context(), req)
		})
		synctest.Wait()
		var resp *ResolveExportResponse
		var resolveErr error
		wg.Go(func() { resp, resolveErr = srv.resolveExports(t.Context(), req) })
		synctest.Wait()
		close(gate)
		wg.Wait()
		assert.True(t, panicked.Load())
		require.NoError(t, resolveErr)
		assert.Equal(t, fakeSingleClosure(req.Imports[0]), resp.Closures[req.Imports[0]])
		assert.Empty(t, srv.batchInflight)
		assert.Equal(t, int32(2), calls.Load())
	})
}

func TestServerCompileIndexIgnoreParity(t *testing.T) {
	for _, ignored := range []bool{false, true} {
		t.Run(fmt.Sprintf("ignored=%t", ignored), func(t *testing.T) {
			t.Setenv(util.EnvOtelcWorkDir, t.TempDir())
			require.NoError(t, os.MkdirAll(util.GetBuildTempDir(), 0o755))
			sets := []*rule.InstRuleSet{
				rule.NewInstRuleSet("example.com/app"),
				rule.NewInstRuleSet("example.com/other"),
			}
			if ignored {
				sets[1].AddIgnoredCallFile(filepath.Join(t.TempDir(), "other.go"))
			}
			matched, err := json.Marshal(sets)
			require.NoError(t, err)
			names := []byte(`{}`)
			require.NoError(t, os.WriteFile(util.GetMatchedRuleFile(), matched, 0o600))
			require.NoError(t, os.WriteFile(util.GetImportNamesFile(), names, 0o600))
			require.NoError(t, compileindex.StoreFromArtifacts(matched, names, sets))
			indexed, ok := compileindex.Lookup("example.com/app")
			require.True(t, ok)
			srv, err := newServer(Config{RuleSets: sets})
			require.NoError(t, err)
			var resp CompileResponse
			require.NoError(t, json.Unmarshal(srv.compileByPkg["example.com/app"], &resp))
			assert.Equal(t, ignored, resp.BuildUsesIgnoreDirective)
			assert.Equal(t, indexed.BuildUsesIgnoreDirective, resp.BuildUsesIgnoreDirective)
		})
	}
}

func TestResolveExportsPGOCacheKeys(t *testing.T) {
	var gotFlags [][]string
	srv, err := newServer(Config{
		PGOProfile: "/tmp/x.pgo",
		ResolveSingle: func(_ context.Context, imp string, _ []string, flags ...string) (map[string]string, error) {
			gotFlags = append(gotFlags, append([]string{}, flags...))
			return fakeSingleClosure(imp), nil
		},
	})
	require.NoError(t, err)
	for _, usePGO := range []bool{false, true} {
		resp, resolveErr := srv.resolveExports(
			t.Context(),
			ResolveExportRequest{Imports: []string{"example.com/hook/a"}, UsePGO: usePGO},
		)
		require.NoError(t, resolveErr)
		assert.Zero(t, resp.CacheHits)
		assert.Equal(t, 1, resp.GoListCalls)
	}
	assert.Equal(t, [][]string{{}, {"-pgo=/tmp/x.pgo"}}, gotFlags)
	resp, err := srv.resolveExports(
		t.Context(),
		ResolveExportRequest{Imports: []string{"example.com/hook/a"}, UsePGO: true},
	)
	require.NoError(t, err)
	assert.Equal(t, 1, resp.CacheHits)
	assert.Zero(t, resp.GoListCalls)
	assert.Len(t, gotFlags, 2)
}

func TestResolveExportsLinkBatchDoesNotExpandOtherPackages(t *testing.T) {
	var gotImports []string
	srv, err := newServer(Config{
		RuleSets: testRuleSets(),
		ResolveBatch: func(_ context.Context, paths, _ []string, _ ...string) (map[string]map[string]string, map[string]error, error) {
			gotImports = slices.Clone(paths)
			return fakeClosures(paths), nil, nil
		},
	})
	require.NoError(t, err)
	resp, err := srv.resolveExports(t.Context(), ResolveExportRequest{Imports: []string{"example.com/hook/a"}})
	require.NoError(t, err)
	assert.Equal(t, []string{"example.com/hook/a"}, gotImports)
	assert.Equal(t, fakeClosures(gotImports), resp.Closures)
}

func TestErrUnavailableCannotBeMutated(t *testing.T) {
	original := ErrUnavailable.Error()
	_ = ex.Wrapf(ErrUnavailable, "first caller")
	assert.Equal(t, original, ErrUnavailable.Error())
	require.ErrorIs(t, ex.Wrapf(ErrUnavailable, "second caller"), ErrUnavailable)
}
