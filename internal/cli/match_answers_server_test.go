package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/yasyf/cc-notes/notes"
	"github.com/yasyf/daemonkit/durable"
	"golang.org/x/sync/errgroup"

	"github.com/yasyf/cc-context/internal/render"
	"github.com/yasyf/cc-context/internal/semsearch/engine"
	"github.com/yasyf/cc-context/internal/semsearch/index"
	"github.com/yasyf/cc-context/internal/vcstest"
)

func runTestAnswerServeChild() int {
	root := os.Getenv("CCX_TEST_ANSWER_SERVER_DIR")
	idle := 10 * time.Second
	if raw := os.Getenv("CCX_TEST_ANSWER_IDLE_MS"); raw != "" {
		if ms, err := strconv.Atoi(raw); err == nil && ms > 0 {
			idle = time.Duration(ms) * time.Millisecond
		}
	}
	ctx, stop := render.WithSignalCancel(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	cfg := answerServerConfig{
		layout:   answerServerLayout{root: root},
		identity: currentAnswerBinaryIdentity,
		newEmbedder: func(context.Context) (index.Embedder, error) {
			return testAnswerEmbedder{}, nil
		},
		lockWait:  answerServerLockWait,
		embedIdle: idle,
		idleExit:  idle,
	}
	if err := runAnswerServer(ctx, cfg); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func testAnswerServerLayout(t *testing.T) answerServerLayout {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "ccxa")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	return answerServerLayout{root: root}
}

func runAnswerSessionOnTestServer(ctx context.Context, t *testing.T, emb index.Embedder, input io.Reader, output io.Writer, repo string, filter notes.AnswerCorpusFilter, k int, noBuild bool) error {
	t.Helper()
	return runAnswerSessionOnTestServerWithWrap(ctx, t, emb, nil, input, output, repo, filter, k, noBuild)
}

func runAnswerSessionOnTestServerWithWrap(ctx context.Context, t *testing.T, emb index.Embedder, wrap func(index.OnlineAnswerFeed) index.OnlineAnswerFeed, input io.Reader, output io.Writer, repo string, filter notes.AnswerCorpusFilter, k int, noBuild bool) error {
	t.Helper()
	layout := testAnswerServerLayout(t)
	id := answerBinaryIdentity{Path: "/test/ccx", Size: 1, MtimeNs: 1}
	srvCtx, srvCancel := context.WithCancel(ctx)
	started := make(chan struct{})
	srvErr := make(chan error, 1)
	cfg := answerServerConfig{
		layout:   layout,
		identity: func() (answerBinaryIdentity, error) { return id, nil },
		newEmbedder: func(context.Context) (index.Embedder, error) {
			return emb, nil
		},
		lockWait:    answerServerLockWait,
		embedIdle:   time.Hour,
		idleExit:    time.Hour,
		onListening: func() { close(started) },
	}
	if wrap != nil {
		cache := index.NewOnlineAnswerCache()
		t.Cleanup(func() {
			if err := cache.Close(); err != nil {
				t.Errorf("wrapped test server cache close=%v", err)
			}
		})
		cfg.search = func(ctx context.Context, feed index.OnlineAnswerFeed, root, query string, excluded []string, limit int) ([]index.OnlineAnswer, error) {
			primed, skip, err := primeColdAnswerFeed(ctx, wrap(feed), root, -1)
			if err != nil || skip {
				return nil, err
			}
			return engine.MatchAnswersCached(ctx, cache, emb, primed, root, query, excluded, limit)
		}
		cfg.searchNoBld = func(ctx context.Context, feed index.OnlineAnswerFeed, root, query string, excluded []string, limit int) ([]index.OnlineAnswer, error) {
			primed, skip, err := primeColdAnswerFeed(ctx, wrap(feed), root, engine.MaxNoBuildSyncDelta)
			if err != nil || skip {
				return nil, err
			}
			return engine.MatchAnswersNoBuildCached(ctx, cache, emb, primed, root, query, excluded, limit)
		}
	}
	go func() {
		srvErr <- runAnswerServer(srvCtx, cfg)
	}()
	select {
	case <-started:
	case err := <-srvErr:
		srvCancel()
		t.Fatalf("test answer server failed before listening: %v", err)
	}
	defer func() {
		srvCancel()
		if err := <-srvErr; err != nil {
			t.Errorf("test answer server exited with %v", err)
		}
	}()
	return runAnswerMatchClient(ctx, answerClientConfig{
		layout:   layout,
		identity: func() (answerBinaryIdentity, error) { return id, nil },
		startServer: func(answerServerLayout) error {
			return errors.New("unexpected server start")
		},
		dialTimeout: answerServerDialTimeout,
		respawnWait: answerServerRespawnWait,
	}, input, output, answerServerRequest{
		Repo:      repo,
		Program:   filter.Program,
		Branch:    filter.Branch,
		Labels:    filter.Labels,
		CorpusDir: filter.CacheDir,
		K:         k,
		NoBuild:   noBuild,
	})
}

func seedAnswerServerFixture(t *testing.T) (string, string, []string) {
	t.Helper()
	t.Setenv("CC_NOTES_ACTOR", "Corpus Test <corpus@example.com>")
	f := vcstest.Repo(t)
	writer := openAnswerWriter(t, f)
	specs := []notes.AnswerSpec{
		{Title: "Deploy freeze", Body: "freeze deploys on Friday", Tags: []string{"scope:durable"}},
		{Title: "Spend cap", Body: "raise spend cap by 2500", Tags: []string{"scope:durable"}},
		{Title: "Branch naming", Body: "use kebab case branch names", Tags: []string{"scope:durable"}},
	}
	ids := make([]string, 0, len(specs))
	for _, spec := range specs {
		answer, _, err := writer.CreateAnswer(t.Context(), spec)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, string(answer.ID))
	}
	return f.Dir, t.TempDir(), ids
}

func queryFrameLine(t *testing.T, query string, exclude []string) string {
	t.Helper()
	if exclude == nil {
		exclude = []string{}
	}
	raw, err := json.Marshal(answerMatchQuery{Type: "query", Query: &query, Exclude: exclude})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw) + "\n"
}

type trackingIdleEmbedder struct {
	mu       sync.Mutex
	lastUsed time.Time
	encodes  atomic.Int64
	releases atomic.Int64
	closes   atomic.Int64
}

func (*trackingIdleEmbedder) Dims() int { return 2 }

func (e *trackingIdleEmbedder) Encode(_ context.Context, texts []string) ([][]float32, error) {
	e.mu.Lock()
	e.lastUsed = time.Now()
	e.mu.Unlock()
	e.encodes.Add(1)
	vectors := make([][]float32, len(texts))
	for i := range vectors {
		vectors[i] = []float32{1, 0}
	}
	return vectors, nil
}

func (e *trackingIdleEmbedder) ReleaseIdle(_ context.Context, cutoff time.Time) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.lastUsed.IsZero() || e.lastUsed.After(cutoff) {
		return false, nil
	}
	e.releases.Add(1)
	return true, nil
}

func (e *trackingIdleEmbedder) Close(context.Context) error {
	e.closes.Add(1)
	return nil
}

func TestAnswerServerLayoutSocketLengthLimit(t *testing.T) {
	long := answerServerLayout{root: "/" + strings.Repeat("a", answerServerSunPathBytes)}
	if _, err := long.socket(); err == nil {
		t.Fatal("expected error for socket path >= 104 bytes")
	}
}

func TestAnswerServerFirstCallStartsAndReusesWarmServer(t *testing.T) {
	repo, corpusDir, ids := seedAnswerServerFixture(t)
	layout := testAnswerServerLayout(t)
	id := answerBinaryIdentity{Path: "/test/ccx", Size: 10, MtimeNs: 20}

	srvCtx, srvCancel := context.WithCancel(t.Context())
	var starts, embedderBuilds atomic.Int64
	srvErr := make(chan error, 1)
	t.Cleanup(func() {
		srvCancel()
		if starts.Load() > 0 {
			if err := <-srvErr; err != nil {
				t.Errorf("server exit=%v", err)
			}
		}
	})

	cfg := answerClientConfig{
		layout:   layout,
		identity: func() (answerBinaryIdentity, error) { return id, nil },
		startServer: func(l answerServerLayout) error {
			starts.Add(1)
			go func() {
				srvErr <- runAnswerServer(srvCtx, answerServerConfig{
					layout:   l,
					identity: func() (answerBinaryIdentity, error) { return id, nil },
					newEmbedder: func(context.Context) (index.Embedder, error) {
						embedderBuilds.Add(1)
						return testAnswerEmbedder{}, nil
					},
					lockWait:  answerServerLockWait,
					embedIdle: time.Hour,
					idleExit:  time.Hour,
				})
			}()
			return nil
		},
		dialTimeout: 3 * time.Second,
		respawnWait: 2 * time.Second,
	}

	req := answerServerRequest{Repo: repo, Labels: []string{"scope:durable"}, CorpusDir: corpusDir, K: 5, NoBuild: true}
	var out1 bytes.Buffer
	if err := runAnswerMatchClient(t.Context(), cfg, strings.NewReader(queryFrameLine(t, "deploy freeze Friday", nil)), &out1, req); err != nil {
		t.Fatal(err)
	}
	res1 := decodeMatchAnswersOutput(t, &out1)
	if len(res1.Answers) == 0 || res1.Answers[0].ID != ids[0] {
		t.Fatalf("first call answers=%+v want top %s", res1.Answers, ids[0])
	}

	var out2 bytes.Buffer
	if err := runAnswerMatchClient(t.Context(), cfg, strings.NewReader(queryFrameLine(t, "spend cap 2500", nil)), &out2, req); err != nil {
		t.Fatal(err)
	}
	res2 := decodeMatchAnswersOutput(t, &out2)
	if len(res2.Answers) == 0 || res2.Answers[0].ID != ids[1] {
		t.Fatalf("second call answers=%+v want top %s", res2.Answers, ids[1])
	}

	if starts.Load() != 1 || embedderBuilds.Load() != 1 {
		t.Fatalf("starts=%d embedderBuilds=%d, want 1/1", starts.Load(), embedderBuilds.Load())
	}
}

func TestAnswerServerSecondServerExitsOnHeldLock(t *testing.T) {
	repo, corpusDir, ids := seedAnswerServerFixture(t)
	layout := testAnswerServerLayout(t)
	id := answerBinaryIdentity{Path: "/test/ccx", Size: 1, MtimeNs: 2}

	srvCtx, srvCancel := context.WithCancel(t.Context())
	started1 := make(chan struct{})
	srv1Err := make(chan error, 1)
	go func() {
		srv1Err <- runAnswerServer(srvCtx, answerServerConfig{
			layout:      layout,
			identity:    func() (answerBinaryIdentity, error) { return id, nil },
			newEmbedder: func(context.Context) (index.Embedder, error) { return testAnswerEmbedder{}, nil },
			lockWait:    answerServerLockWait,
			embedIdle:   time.Hour,
			idleExit:    time.Hour,
			onListening: func() { close(started1) },
		})
	}()
	select {
	case <-started1:
	case err := <-srv1Err:
		srvCancel()
		t.Fatalf("server 1 failed: %v", err)
	}
	defer func() {
		srvCancel()
		if err := <-srv1Err; err != nil {
			t.Errorf("server 1 exit=%v", err)
		}
	}()

	var secondListened atomic.Bool
	err := runAnswerServer(t.Context(), answerServerConfig{
		layout:      layout,
		identity:    func() (answerBinaryIdentity, error) { return id, nil },
		newEmbedder: func(context.Context) (index.Embedder, error) { return testAnswerEmbedder{}, nil },
		lockWait:    30 * time.Millisecond,
		embedIdle:   time.Hour,
		idleExit:    time.Hour,
		onListening: func() { secondListened.Store(true) },
	})
	if err != nil {
		t.Fatalf("second server err=%v, want nil (exit 0 on held lock)", err)
	}
	if secondListened.Load() {
		t.Fatal("second server bound socket while first held lock")
	}

	var out bytes.Buffer
	req := answerServerRequest{Repo: repo, Labels: []string{"scope:durable"}, CorpusDir: corpusDir, K: 5, NoBuild: true}
	err = runAnswerMatchClient(t.Context(), answerClientConfig{
		layout:      layout,
		identity:    func() (answerBinaryIdentity, error) { return id, nil },
		startServer: func(answerServerLayout) error { return errors.New("unexpected restart") },
		dialTimeout: answerServerDialTimeout,
		respawnWait: answerServerRespawnWait,
	}, strings.NewReader(queryFrameLine(t, "deploy freeze Friday", nil)), &out, req)
	if err != nil {
		t.Fatal(err)
	}
	res := decodeMatchAnswersOutput(t, &out)
	if len(res.Answers) == 0 || res.Answers[0].ID != ids[0] {
		t.Fatalf("post-second-server answers=%+v want %s", res.Answers, ids[0])
	}
}

func TestAnswerServerIdentityMismatchRetiresDrainsAndRestarts(t *testing.T) {
	repo, corpusDir, ids := seedAnswerServerFixture(t)
	layout := testAnswerServerLayout(t)
	idOld := answerBinaryIdentity{Path: "/test/ccx-v1", Size: 100, MtimeNs: 1}
	idNew := answerBinaryIdentity{Path: "/test/ccx-v2", Size: 200, MtimeNs: 2}

	inFlightStarted := make(chan struct{})
	releaseInFlight := make(chan struct{})
	var inFlightOnce sync.Once

	srv1Ctx, srv1Cancel := context.WithCancel(t.Context())
	defer srv1Cancel()
	srv1Listening := make(chan struct{})
	srv1Done := make(chan error, 1)
	go func() {
		srv1Done <- runAnswerServer(srv1Ctx, answerServerConfig{
			layout:   layout,
			identity: func() (answerBinaryIdentity, error) { return idOld, nil },
			searchNoBld: func(ctx context.Context, _ index.OnlineAnswerFeed, _, _ string, _ []string, _ int) ([]index.OnlineAnswer, error) {
				inFlightOnce.Do(func() { close(inFlightStarted) })
				select {
				case <-releaseInFlight:
					return []index.OnlineAnswer{{ID: ids[0]}}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			},
			lockWait:    answerServerLockWait,
			embedIdle:   time.Hour,
			idleExit:    time.Hour,
			onListening: func() { close(srv1Listening) },
		})
	}()
	select {
	case <-srv1Listening:
	case err := <-srv1Done:
		t.Fatalf("old server failed: %v", err)
	}

	req := answerServerRequest{Repo: repo, Labels: []string{"scope:durable"}, CorpusDir: corpusDir, K: 5, NoBuild: true}
	var out1 bytes.Buffer
	client1Err := make(chan error, 1)
	go func() {
		client1Err <- runAnswerMatchClient(t.Context(), answerClientConfig{
			layout:      layout,
			identity:    func() (answerBinaryIdentity, error) { return idOld, nil },
			startServer: func(answerServerLayout) error { return errors.New("client 1 should not start server") },
			dialTimeout: answerServerDialTimeout,
			respawnWait: answerServerRespawnWait,
		}, strings.NewReader(queryFrameLine(t, "old request", nil)), &out1, req)
	}()
	<-inFlightStarted

	testCtx := t.Context()
	srv2Ctx, srv2Cancel := context.WithCancel(testCtx)
	sawOutdated := make(chan struct{})
	var sawOutdatedOnce sync.Once
	var srv2Served atomic.Int64
	var srv2Mu sync.Mutex
	var srv2Done []chan error
	t.Cleanup(func() {
		srv2Cancel()
		srv2Mu.Lock()
		chans := append([]chan error(nil), srv2Done...)
		srv2Mu.Unlock()
		for _, ch := range chans {
			if err := <-ch; err != nil {
				t.Errorf("new server exit=%v", err)
			}
		}
	})

	var out2 bytes.Buffer
	client2Err := make(chan error, 1)
	go func() {
		client2Err <- runAnswerMatchClient(testCtx, answerClientConfig{
			layout:   layout,
			identity: func() (answerBinaryIdentity, error) { return idNew, nil },
			startServer: func(l answerServerLayout) error {
				sawOutdatedOnce.Do(func() { close(sawOutdated) })
				ch := make(chan error, 1)
				srv2Mu.Lock()
				srv2Done = append(srv2Done, ch)
				srv2Mu.Unlock()
				go func() {
					ch <- runAnswerServer(srv2Ctx, answerServerConfig{
						layout:   l,
						identity: func() (answerBinaryIdentity, error) { return idNew, nil },
						searchNoBld: func(context.Context, index.OnlineAnswerFeed, string, string, []string, int) ([]index.OnlineAnswer, error) {
							srv2Served.Add(1)
							return []index.OnlineAnswer{{ID: ids[1]}}, nil
						},
						lockWait:  30 * time.Millisecond,
						embedIdle: time.Hour,
						idleExit:  time.Hour,
					})
				}()
				return nil
			},
			dialTimeout: 3 * time.Second,
			respawnWait: 40 * time.Millisecond,
		}, strings.NewReader(queryFrameLine(t, "new request", nil)), &out2, req)
	}()

	<-sawOutdated
	select {
	case err := <-srv1Done:
		t.Fatalf("old server exited before draining in-flight request: %v", err)
	default:
	}

	close(releaseInFlight)

	if err := <-client1Err; err != nil {
		t.Fatalf("in-flight client 1 failed during drain: %v", err)
	}
	res1 := decodeMatchAnswersOutput(t, &out1)
	if len(res1.Answers) != 1 || res1.Answers[0].ID != ids[0] {
		t.Fatalf("client 1 answers=%+v want [%s]", res1.Answers, ids[0])
	}
	if err := <-srv1Done; err != nil {
		t.Fatalf("old server exited with %v, want nil", err)
	}
	if err := <-client2Err; err != nil {
		t.Fatalf("upgraded client 2 failed: %v", err)
	}
	res2 := decodeMatchAnswersOutput(t, &out2)
	if len(res2.Answers) != 1 || res2.Answers[0].ID != ids[1] {
		t.Fatalf("client 2 answers=%+v want [%s]", res2.Answers, ids[1])
	}
	if srv2Served.Load() != 1 {
		t.Fatalf("new server served=%d, want 1", srv2Served.Load())
	}
}

func TestAnswerServerIdleReleaseAndExit(t *testing.T) {
	t.Run("releases embedder then exits on idle", func(t *testing.T) {
		repo, corpusDir, ids := seedAnswerServerFixture(t)
		layout := testAnswerServerLayout(t)
		id := answerBinaryIdentity{Path: "/test/ccx", Size: 1, MtimeNs: 1}
		emb := &trackingIdleEmbedder{}

		listening := make(chan struct{})
		srvErr := make(chan error, 1)
		go func() {
			srvErr <- runAnswerServer(t.Context(), answerServerConfig{
				layout:      layout,
				identity:    func() (answerBinaryIdentity, error) { return id, nil },
				newEmbedder: func(context.Context) (index.Embedder, error) { return emb, nil },
				lockWait:    answerServerLockWait,
				embedIdle:   40 * time.Millisecond,
				idleExit:    120 * time.Millisecond,
				onListening: func() { close(listening) },
			})
		}()
		select {
		case <-listening:
		case err := <-srvErr:
			t.Fatalf("server failed to start: %v", err)
		}

		var out bytes.Buffer
		req := answerServerRequest{Repo: repo, Labels: []string{"scope:durable"}, CorpusDir: corpusDir, K: 5, NoBuild: true}
		err := runAnswerMatchClient(t.Context(), answerClientConfig{
			layout:      layout,
			identity:    func() (answerBinaryIdentity, error) { return id, nil },
			startServer: func(answerServerLayout) error { return errors.New("unexpected start") },
			dialTimeout: answerServerDialTimeout,
			respawnWait: answerServerRespawnWait,
		}, strings.NewReader(queryFrameLine(t, "deploy freeze Friday", nil)), &out, req)
		if err != nil {
			t.Fatal(err)
		}
		res := decodeMatchAnswersOutput(t, &out)
		if len(res.Answers) == 0 || res.Answers[0].ID != ids[0] {
			t.Fatalf("answers=%+v want %s", res.Answers, ids[0])
		}

		select {
		case err := <-srvErr:
			if err != nil {
				t.Fatalf("idle exit err=%v, want nil", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("server did not exit on idle")
		}
		if emb.releases.Load() < 1 {
			t.Fatalf("embedder ReleaseIdle calls=%d, want >= 1", emb.releases.Load())
		}
		if emb.closes.Load() != 1 {
			t.Fatalf("embedder Close calls=%d, want 1", emb.closes.Load())
		}
		lockCtx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		lock, err := durable.AcquireLock(lockCtx, layout.serveLockPath())
		if err != nil {
			t.Fatalf("serve lock still held after idle exit: %v", err)
		}
		_ = lock.Close()
	})

	t.Run("active request suppresses idle release and exit", func(t *testing.T) {
		repo, corpusDir, ids := seedAnswerServerFixture(t)
		layout := testAnswerServerLayout(t)
		id := answerBinaryIdentity{Path: "/test/ccx", Size: 1, MtimeNs: 1}
		emb := &trackingIdleEmbedder{}

		var slowDone atomic.Bool
		searchCache := index.NewOnlineAnswerCache()
		t.Cleanup(func() {
			if err := searchCache.Close(); err != nil {
				t.Errorf("search cache close=%v", err)
			}
		})
		listening := make(chan struct{})
		srvErr := make(chan error, 1)
		go func() {
			srvErr <- runAnswerServer(t.Context(), answerServerConfig{
				layout:      layout,
				identity:    func() (answerBinaryIdentity, error) { return id, nil },
				newEmbedder: func(context.Context) (index.Embedder, error) { return emb, nil },
				searchNoBld: func(ctx context.Context, feed index.OnlineAnswerFeed, root, query string, excluded []string, k int) ([]index.OnlineAnswer, error) {
					if !slowDone.Swap(true) {
						timer := time.NewTimer(400 * time.Millisecond)
						defer timer.Stop()
						select {
						case <-timer.C:
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					}
					return engine.MatchAnswersNoBuildCached(ctx, searchCache, emb, feed, root, query, excluded, k)
				},
				lockWait:    answerServerLockWait,
				embedIdle:   80 * time.Millisecond,
				idleExit:    250 * time.Millisecond,
				onListening: func() { close(listening) },
			})
		}()
		select {
		case <-listening:
		case err := <-srvErr:
			t.Fatalf("server failed to start: %v", err)
		}

		clientCfg := answerClientConfig{
			layout:      layout,
			identity:    func() (answerBinaryIdentity, error) { return id, nil },
			startServer: func(answerServerLayout) error { return errors.New("unexpected start") },
			dialTimeout: answerServerDialTimeout,
			respawnWait: answerServerRespawnWait,
		}
		req := answerServerRequest{Repo: repo, Labels: []string{"scope:durable"}, CorpusDir: corpusDir, K: 5, NoBuild: true}

		var out1 bytes.Buffer
		if err := runAnswerMatchClient(t.Context(), clientCfg, strings.NewReader(queryFrameLine(t, "deploy freeze Friday", nil)), &out1, req); err != nil {
			t.Fatal(err)
		}
		if emb.releases.Load() != 0 {
			t.Fatalf("ReleaseIdle fired during active request: count=%d", emb.releases.Load())
		}

		var out2 bytes.Buffer
		if err := runAnswerMatchClient(t.Context(), clientCfg, strings.NewReader(queryFrameLine(t, "spend cap 2500", nil)), &out2, req); err != nil {
			t.Fatalf("follow-up request after slow request failed: %v", err)
		}
		res2 := decodeMatchAnswersOutput(t, &out2)
		if len(res2.Answers) == 0 || res2.Answers[0].ID != ids[1] {
			t.Fatalf("follow-up answers=%+v want %s", res2.Answers, ids[1])
		}

		select {
		case err := <-srvErr:
			if err != nil {
				t.Fatalf("post-active idle exit err=%v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("server did not exit once idle resumed")
		}
	})
}

func TestAnswerServerSurvivesClientKilledMidRequest(t *testing.T) {
	repo, corpusDir, ids := seedAnswerServerFixture(t)
	layout := testAnswerServerLayout(t)
	id := answerBinaryIdentity{Path: "/test/ccx", Size: 1, MtimeNs: 1}

	var armBlock atomic.Bool
	inSearch := make(chan struct{})
	releaseSearch := make(chan struct{})
	searchDone := make(chan struct{})
	searchCache := index.NewOnlineAnswerCache()
	t.Cleanup(func() {
		if err := searchCache.Close(); err != nil {
			t.Errorf("search cache close=%v", err)
		}
	})

	srvCtx, srvCancel := context.WithCancel(t.Context())
	listening := make(chan struct{})
	srvErr := make(chan error, 1)
	go func() {
		srvErr <- runAnswerServer(srvCtx, answerServerConfig{
			layout:   layout,
			identity: func() (answerBinaryIdentity, error) { return id, nil },
			searchNoBld: func(ctx context.Context, feed index.OnlineAnswerFeed, root, query string, excluded []string, k int) ([]index.OnlineAnswer, error) {
				if armBlock.CompareAndSwap(true, false) {
					close(inSearch)
					<-releaseSearch
					defer close(searchDone)
				}
				return engine.MatchAnswersNoBuildCached(ctx, searchCache, testAnswerEmbedder{}, feed, root, query, excluded, k)
			},
			lockWait:    answerServerLockWait,
			embedIdle:   time.Hour,
			idleExit:    time.Hour,
			onListening: func() { close(listening) },
		})
	}()
	select {
	case <-listening:
	case err := <-srvErr:
		srvCancel()
		t.Fatalf("server failed: %v", err)
	}
	defer func() {
		srvCancel()
		if err := <-srvErr; err != nil {
			t.Errorf("server exit=%v", err)
		}
	}()

	socket, err := layout.socket()
	if err != nil {
		t.Fatal(err)
	}
	req := answerServerRequest{Identity: id, Repo: repo, Labels: []string{"scope:durable"}, CorpusDir: corpusDir, K: 5, NoBuild: true}
	header, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	header = append(header, '\n')

	assertServing := func(step string) {
		t.Helper()
		var out bytes.Buffer
		err := runAnswerMatchClient(t.Context(), answerClientConfig{
			layout:      layout,
			identity:    func() (answerBinaryIdentity, error) { return id, nil },
			startServer: func(answerServerLayout) error { return errors.New("unexpected restart") },
			dialTimeout: answerServerDialTimeout,
			respawnWait: answerServerRespawnWait,
		}, strings.NewReader(queryFrameLine(t, "deploy freeze Friday", nil)), &out, req)
		if err != nil {
			t.Fatalf("after %s: %v", step, err)
		}
		res := decodeMatchAnswersOutput(t, &out)
		if len(res.Answers) == 0 || res.Answers[0].ID != ids[0] {
			t.Fatalf("after %s answers=%+v want %s", step, res.Answers, ids[0])
		}
	}

	c1, err := (&net.Dialer{}).DialContext(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	_ = c1.Close()
	assertServing("kill before header")

	c2, err := (&net.Dialer{}).DialContext(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c2.Write(header); err != nil {
		_ = c2.Close()
		t.Fatal(err)
	}
	if _, err := bufio.NewReader(c2).ReadBytes('\n'); err != nil {
		_ = c2.Close()
		t.Fatal(err)
	}
	_ = c2.Close()
	assertServing("kill before query")

	armBlock.Store(true)
	c3, err := (&net.Dialer{}).DialContext(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c3.Write(header); err != nil {
		_ = c3.Close()
		t.Fatal(err)
	}
	if _, err := bufio.NewReader(c3).ReadBytes('\n'); err != nil {
		_ = c3.Close()
		t.Fatal(err)
	}
	if _, err := c3.Write([]byte(queryFrameLine(t, "spend cap", nil))); err != nil {
		_ = c3.Close()
		t.Fatal(err)
	}
	<-inSearch
	_ = c3.Close()
	close(releaseSearch)
	<-searchDone
	assertServing("kill mid-search")
}

func TestAnswerServerConcurrentFirstCallsSingleServer(t *testing.T) {
	repo, corpusDir, ids := seedAnswerServerFixture(t)
	layout := testAnswerServerLayout(t)
	id := answerBinaryIdentity{Path: "/test/ccx", Size: 1, MtimeNs: 1}

	srvCtx, srvCancel := context.WithCancel(t.Context())
	var listeningCount atomic.Int64
	var mu sync.Mutex
	var srvChans []chan error
	t.Cleanup(func() {
		srvCancel()
		mu.Lock()
		chans := append([]chan error(nil), srvChans...)
		mu.Unlock()
		for _, ch := range chans {
			if err := <-ch; err != nil {
				t.Errorf("server exit=%v", err)
			}
		}
	})

	clientCfg := answerClientConfig{
		layout:   layout,
		identity: func() (answerBinaryIdentity, error) { return id, nil },
		startServer: func(l answerServerLayout) error {
			ch := make(chan error, 1)
			mu.Lock()
			srvChans = append(srvChans, ch)
			mu.Unlock()
			go func() {
				ch <- runAnswerServer(srvCtx, answerServerConfig{
					layout:      l,
					identity:    func() (answerBinaryIdentity, error) { return id, nil },
					newEmbedder: func(context.Context) (index.Embedder, error) { return testAnswerEmbedder{}, nil },
					lockWait:    30 * time.Millisecond,
					embedIdle:   time.Hour,
					idleExit:    time.Hour,
					onListening: func() { listeningCount.Add(1) },
				})
			}()
			return nil
		},
		dialTimeout: 3 * time.Second,
		respawnWait: 60 * time.Millisecond,
	}

	req := answerServerRequest{Repo: repo, Labels: []string{"scope:durable"}, CorpusDir: corpusDir, K: 5, NoBuild: true}
	query := queryFrameLine(t, "deploy freeze Friday", nil)
	startGate := make(chan struct{})
	var group errgroup.Group
	for range 8 {
		group.Go(func() error {
			<-startGate
			var out bytes.Buffer
			if err := runAnswerMatchClient(t.Context(), clientCfg, strings.NewReader(query), &out, req); err != nil {
				return err
			}
			var ready map[string]any
			var res answerMatchResult
			dec := json.NewDecoder(&out)
			if err := dec.Decode(&ready); err != nil {
				return err
			}
			if err := dec.Decode(&res); err != nil {
				return err
			}
			if len(res.Answers) == 0 || res.Answers[0].ID != ids[0] {
				return fmt.Errorf("unexpected answers %+v", res.Answers)
			}
			return nil
		})
	}
	close(startGate)
	if err := group.Wait(); err != nil {
		t.Fatal(err)
	}
	if got := listeningCount.Load(); got != 1 {
		t.Fatalf("listening servers=%d, want 1", got)
	}
}

func TestAnswerServerProtocolByteIdenticalToInProcess(t *testing.T) {
	repo, _, ids := seedAnswerServerFixture(t)
	missingRepo := t.TempDir()
	layout := testAnswerServerLayout(t)
	id := answerBinaryIdentity{Path: "/test/ccx", Size: 1, MtimeNs: 1}

	srvCtx, srvCancel := context.WithCancel(t.Context())
	listening := make(chan struct{})
	srvErr := make(chan error, 1)
	go func() {
		srvErr <- runAnswerServer(srvCtx, answerServerConfig{
			layout:      layout,
			identity:    func() (answerBinaryIdentity, error) { return id, nil },
			newEmbedder: func(context.Context) (index.Embedder, error) { return testAnswerEmbedder{}, nil },
			lockWait:    answerServerLockWait,
			embedIdle:   time.Hour,
			idleExit:    time.Hour,
			onListening: func() { close(listening) },
		})
	}()
	select {
	case <-listening:
	case err := <-srvErr:
		srvCancel()
		t.Fatalf("server failed: %v", err)
	}
	defer func() {
		srvCancel()
		if err := <-srvErr; err != nil {
			t.Errorf("server exit=%v", err)
		}
	}()

	clientCfg := answerClientConfig{
		layout:      layout,
		identity:    func() (answerBinaryIdentity, error) { return id, nil },
		startServer: func(answerServerLayout) error { return errors.New("unexpected restart") },
		dialTimeout: answerServerDialTimeout,
		respawnWait: answerServerRespawnWait,
	}

	cases := []struct {
		name    string
		repo    string
		labels  []string
		noBuild bool
		input   string
	}{
		{name: "normal no-build", repo: repo, labels: []string{"scope:durable"}, noBuild: true, input: queryFrameLine(t, "deploy freeze Friday", nil)},
		{name: "normal full", repo: repo, labels: []string{"scope:durable"}, noBuild: false, input: queryFrameLine(t, "spend cap 2500", nil)},
		{name: "with exclude", repo: repo, labels: []string{"scope:durable"}, noBuild: true, input: queryFrameLine(t, "deploy freeze Friday", []string{ids[0]})},
		{name: "blank query", repo: repo, labels: []string{"scope:durable"}, noBuild: true, input: queryFrameLine(t, "   ", nil)},
		{name: "empty query", repo: repo, labels: []string{"scope:durable"}, noBuild: true, input: queryFrameLine(t, "", nil)},
		{name: "empty corpus", repo: repo, labels: []string{"scope:nonexistent"}, noBuild: true, input: queryFrameLine(t, "deploy freeze", nil)},
		{name: "all excluded", repo: repo, labels: []string{"scope:durable"}, noBuild: true, input: queryFrameLine(t, "deploy freeze", ids)},
		{name: "empty eof", repo: repo, labels: []string{"scope:durable"}, noBuild: true, input: ""},
		{name: "partial json", repo: repo, labels: []string{"scope:durable"}, noBuild: true, input: `{"type":"query"`},
		{name: "wrong type", repo: repo, labels: []string{"scope:durable"}, noBuild: true, input: `{"type":"other","query":"x"}` + "\n"},
		{name: "missing query", repo: repo, labels: []string{"scope:durable"}, noBuild: true, input: `{"type":"query"}` + "\n"},
		{name: "invalid utf8", repo: repo, labels: []string{"scope:durable"}, noBuild: true, input: "{\"type\":\"query\",\"query\":\"\xff\"}\n"},
		{name: "source failure before ready", repo: missingRepo, labels: []string{"scope:durable"}, noBuild: true, input: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			directRoot := t.TempDir()
			serverRoot := t.TempDir()

			var wantOut bytes.Buffer
			wantErr := runAnswerMatchWith(t.Context(), strings.NewReader(tc.input), &wantOut, tc.repo, notes.AnswerCorpusFilter{Labels: tc.labels, CacheDir: directRoot}, 5, testServerAnswerSearcher(t, testAnswerEmbedder{}, tc.noBuild))

			var gotOut bytes.Buffer
			req := answerServerRequest{Repo: tc.repo, Labels: tc.labels, CorpusDir: serverRoot, K: 5, NoBuild: tc.noBuild}
			gotErr := runAnswerMatchClient(t.Context(), clientCfg, strings.NewReader(tc.input), &gotOut, req)

			if !bytes.Equal(gotOut.Bytes(), wantOut.Bytes()) {
				t.Fatalf("stdout mismatch\ngot:  %q\nwant: %q", gotOut.String(), wantOut.String())
			}
			if (gotErr != nil) != (wantErr != nil) {
				t.Fatalf("err presence mismatch: got=%v want=%v", gotErr, wantErr)
			}
			if gotErr != nil && gotErr.Error() != wantErr.Error() {
				t.Fatalf("err text mismatch:\ngot:  %q\nwant: %q", gotErr.Error(), wantErr.Error())
			}
		})
	}

	t.Run("pipe session matches hook framing", func(t *testing.T) {
		stdinR, stdinW := io.Pipe()
		stdoutR, stdoutW := io.Pipe()
		defer func() { _ = stdinW.Close() }()
		defer func() { _ = stdoutR.Close() }()

		req := answerServerRequest{Repo: repo, Labels: []string{"scope:durable"}, CorpusDir: t.TempDir(), K: 5, NoBuild: true}
		done := make(chan error, 1)
		go func() {
			err := runAnswerMatchClient(t.Context(), clientCfg, stdinR, stdoutW, req)
			_ = stdoutW.Close()
			done <- err
		}()

		outReader := bufio.NewReader(stdoutR)
		readyLine, err := outReader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read ready: %v", err)
		}
		if string(readyLine) != "{\"type\":\"ready\",\"protocol\":1}\n" {
			t.Fatalf("ready=%q", string(readyLine))
		}

		if _, err := io.WriteString(stdinW, queryFrameLine(t, "deploy freeze Friday", nil)); err != nil {
			t.Fatalf("write query: %v", err)
		}

		resultLine, err := outReader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read result: %v", err)
		}
		var result answerMatchResult
		if err := json.Unmarshal(resultLine, &result); err != nil {
			t.Fatalf("decode result: %v", err)
		}
		if result.Type != "result" || len(result.Answers) == 0 || result.Answers[0].ID != ids[0] {
			t.Fatalf("pipe result=%+v want top %s", result, ids[0])
		}

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("pipe client err=%v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("client blocked waiting for stdin close after result")
		}
	})
}

func TestAnswerServerDetachedLaunchAndRetire(t *testing.T) {
	repo, corpusDir, ids := seedAnswerServerFixture(t)
	layout := testAnswerServerLayout(t)
	t.Setenv("CCX_TEST_ANSWER_SERVER_DIR", layout.root)
	t.Setenv("CCX_TEST_ANSWER_IDLE_MS", "15000")

	retireDetached := func() {
		socket, err := layout.socket()
		if err != nil {
			return
		}
		conn, err := (&net.Dialer{Timeout: 200 * time.Millisecond}).DialContext(context.Background(), "unix", socket)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		mismatch, err := json.Marshal(answerServerRequest{
			Identity: answerBinaryIdentity{Path: "/retire/mismatch", Size: 0, MtimeNs: 0},
		})
		if err != nil {
			return
		}
		_, _ = conn.Write(append(mismatch, '\n'))
		_, _ = bufio.NewReader(conn).ReadBytes('\n')
	}
	t.Cleanup(retireDetached)

	req := answerServerRequest{Repo: repo, Labels: []string{"scope:durable"}, CorpusDir: corpusDir, K: 5, NoBuild: true}
	var out1 bytes.Buffer
	err := runAnswerMatchClient(t.Context(), answerClientConfig{
		layout:      layout,
		identity:    currentAnswerBinaryIdentity,
		startServer: launchDetachedAnswerServer,
		dialTimeout: 5 * time.Second,
		respawnWait: time.Second,
	}, strings.NewReader(queryFrameLine(t, "deploy freeze Friday", nil)), &out1, req)
	if err != nil {
		t.Fatalf("first detached call failed: %v", err)
	}
	res1 := decodeMatchAnswersOutput(t, &out1)
	if len(res1.Answers) == 0 || res1.Answers[0].ID != ids[0] {
		t.Fatalf("first detached answers=%+v want %s", res1.Answers, ids[0])
	}

	var out2 bytes.Buffer
	err = runAnswerMatchClient(t.Context(), answerClientConfig{
		layout:      layout,
		identity:    currentAnswerBinaryIdentity,
		startServer: func(answerServerLayout) error { return errors.New("should reuse detached server") },
		dialTimeout: answerServerDialTimeout,
		respawnWait: answerServerRespawnWait,
	}, strings.NewReader(queryFrameLine(t, "spend cap 2500", nil)), &out2, req)
	if err != nil {
		t.Fatalf("warm detached call failed: %v", err)
	}
	res2 := decodeMatchAnswersOutput(t, &out2)
	if len(res2.Answers) == 0 || res2.Answers[0].ID != ids[1] {
		t.Fatalf("warm detached answers=%+v want %s", res2.Answers, ids[1])
	}

	lockCtx, cancelLock := context.WithTimeout(t.Context(), 50*time.Millisecond)
	_, lockErr := durable.AcquireLock(lockCtx, layout.serveLockPath())
	cancelLock()
	if !errors.Is(lockErr, durable.ErrLockBusy) {
		t.Fatalf("detached server lock probe=%v, want ErrLockBusy", lockErr)
	}
	if _, err := os.Stat(layout.logPath()); err != nil {
		t.Fatalf("detached server log missing: %v", err)
	}

	socket, err := layout.socket()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	mismatch, err := json.Marshal(answerServerRequest{
		Identity: answerBinaryIdentity{Path: "/retire/mismatch", Size: 0, MtimeNs: 0},
	})
	if err != nil {
		_ = conn.Close()
		t.Fatal(err)
	}
	if _, err := conn.Write(append(mismatch, '\n')); err != nil {
		_ = conn.Close()
		t.Fatal(err)
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	_ = conn.Close()
	if err != nil {
		t.Fatalf("read outdated frame: %v", err)
	}
	var ctrl answerServerControl
	if err := json.Unmarshal(line, &ctrl); err != nil || ctrl.Type != "outdated" {
		t.Fatalf("mismatch reply=%q err=%v, want outdated", string(line), err)
	}

	releaseCtx, cancelRelease := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancelRelease()
	lock, err := durable.AcquireLock(releaseCtx, layout.serveLockPath())
	if err != nil {
		t.Fatalf("detached server did not release lock on retire: %v", err)
	}
	_ = lock.Close()
}

func TestAnswerServerClientHandshakeReadDeadline(t *testing.T) {
	t.Run("silent listener fails within dial bound", func(t *testing.T) {
		layout := testAnswerServerLayout(t)
		if err := layout.ensure(); err != nil {
			t.Fatal(err)
		}
		socket, err := layout.socket()
		if err != nil {
			t.Fatal(err)
		}
		ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", socket)
		if err != nil {
			t.Fatal(err)
		}

		var mu sync.Mutex
		var accepted []net.Conn
		acceptDone := make(chan struct{})
		go func() {
			defer close(acceptDone)
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				mu.Lock()
				accepted = append(accepted, conn)
				mu.Unlock()
			}
		}()
		t.Cleanup(func() {
			_ = ln.Close()
			<-acceptDone
			mu.Lock()
			for _, conn := range accepted {
				_ = conn.Close()
			}
			mu.Unlock()
		})

		dialTimeout := 150 * time.Millisecond
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()

		var out bytes.Buffer
		start := time.Now()
		err = runAnswerMatchClient(ctx, answerClientConfig{
			layout: layout,
			identity: func() (answerBinaryIdentity, error) {
				return answerBinaryIdentity{Path: "/test/ccx", Size: 1, MtimeNs: 1}, nil
			},
			startServer: func(answerServerLayout) error { return errors.New("unexpected server start") },
			dialTimeout: dialTimeout,
			respawnWait: 50 * time.Millisecond,
		}, strings.NewReader(""), &out, answerServerRequest{Repo: t.TempDir(), CorpusDir: t.TempDir(), K: 5, NoBuild: true})
		elapsed := time.Since(start)

		if err == nil {
			t.Fatal("expected handshake timeout error from silent listener, got nil")
		}
		if ctx.Err() != nil {
			t.Fatalf("client hung until outer context expired (%v): %v", elapsed, err)
		}
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("handshake err=%v, want os.ErrDeadlineExceeded", err)
		}
		if elapsed > dialTimeout+400*time.Millisecond {
			t.Fatalf("handshake timeout took %v, want <= %v", elapsed, dialTimeout+400*time.Millisecond)
		}
	})

	t.Run("relay clears read deadline after ready frame", func(t *testing.T) {
		repo, corpusDir, ids := seedAnswerServerFixture(t)
		layout := testAnswerServerLayout(t)
		id := answerBinaryIdentity{Path: "/test/ccx", Size: 1, MtimeNs: 1}

		srvCtx, srvCancel := context.WithCancel(t.Context())
		listening := make(chan struct{})
		srvErr := make(chan error, 1)
		go func() {
			srvErr <- runAnswerServer(srvCtx, answerServerConfig{
				layout:   layout,
				identity: func() (answerBinaryIdentity, error) { return id, nil },
				searchNoBld: func(ctx context.Context, _ index.OnlineAnswerFeed, _, _ string, _ []string, _ int) ([]index.OnlineAnswer, error) {
					timer := time.NewTimer(450 * time.Millisecond)
					defer timer.Stop()
					select {
					case <-timer.C:
						return []index.OnlineAnswer{{ID: ids[0]}}, nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				},
				lockWait:    answerServerLockWait,
				embedIdle:   time.Hour,
				idleExit:    time.Hour,
				onListening: func() { close(listening) },
			})
		}()
		select {
		case <-listening:
		case err := <-srvErr:
			srvCancel()
			t.Fatalf("server failed: %v", err)
		}
		defer func() {
			srvCancel()
			if err := <-srvErr; err != nil {
				t.Errorf("server exit=%v", err)
			}
		}()

		var out bytes.Buffer
		req := answerServerRequest{Repo: repo, Labels: []string{"scope:durable"}, CorpusDir: corpusDir, K: 5, NoBuild: true}
		err := runAnswerMatchClient(t.Context(), answerClientConfig{
			layout:      layout,
			identity:    func() (answerBinaryIdentity, error) { return id, nil },
			startServer: func(answerServerLayout) error { return errors.New("unexpected restart") },
			dialTimeout: 300 * time.Millisecond,
			respawnWait: 50 * time.Millisecond,
		}, strings.NewReader(queryFrameLine(t, "deploy freeze", nil)), &out, req)
		if err != nil {
			t.Fatalf("slow search after ready frame failed: %v", err)
		}
		res := decodeMatchAnswersOutput(t, &out)
		if len(res.Answers) != 1 || res.Answers[0].ID != ids[0] {
			t.Fatalf("answers=%+v want [%s]", res.Answers, ids[0])
		}
	})
}

func TestAnswerServerRetiringReleasesLockWhileDraining(t *testing.T) {
	repo, corpusDir, ids := seedAnswerServerFixture(t)
	layout := testAnswerServerLayout(t)
	idOld := answerBinaryIdentity{Path: "/test/ccx-v1", Size: 100, MtimeNs: 1}
	idNew := answerBinaryIdentity{Path: "/test/ccx-v2", Size: 200, MtimeNs: 2}

	inFlightStarted := make(chan struct{})
	releaseInFlight := make(chan struct{})
	var inFlightOnce, releaseOnce sync.Once
	releaseDrain := func() { releaseOnce.Do(func() { close(releaseInFlight) }) }
	defer releaseDrain()

	srv1Ctx, srv1Cancel := context.WithCancel(t.Context())
	defer srv1Cancel()
	srv1Listening := make(chan struct{})
	srv1Done := make(chan error, 1)
	go func() {
		srv1Done <- runAnswerServer(srv1Ctx, answerServerConfig{
			layout:   layout,
			identity: func() (answerBinaryIdentity, error) { return idOld, nil },
			searchNoBld: func(ctx context.Context, _ index.OnlineAnswerFeed, _, _ string, _ []string, _ int) ([]index.OnlineAnswer, error) {
				inFlightOnce.Do(func() { close(inFlightStarted) })
				select {
				case <-releaseInFlight:
					return []index.OnlineAnswer{{ID: ids[0]}}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			},
			lockWait:    answerServerLockWait,
			embedIdle:   time.Hour,
			idleExit:    time.Hour,
			onListening: func() { close(srv1Listening) },
		})
	}()
	select {
	case <-srv1Listening:
	case err := <-srv1Done:
		t.Fatalf("old server failed: %v", err)
	}

	req := answerServerRequest{Repo: repo, Labels: []string{"scope:durable"}, CorpusDir: corpusDir, K: 5, NoBuild: true}
	var out1 bytes.Buffer
	client1Err := make(chan error, 1)
	go func() {
		client1Err <- runAnswerMatchClient(t.Context(), answerClientConfig{
			layout:      layout,
			identity:    func() (answerBinaryIdentity, error) { return idOld, nil },
			startServer: func(answerServerLayout) error { return errors.New("client 1 should not start server") },
			dialTimeout: answerServerDialTimeout,
			respawnWait: answerServerRespawnWait,
		}, strings.NewReader(queryFrameLine(t, "old request", nil)), &out1, req)
	}()
	<-inFlightStarted

	srv2Ctx, srv2Cancel := context.WithCancel(t.Context())
	var srv2Starts, srv2Served atomic.Int64
	var srv2Mu sync.Mutex
	var srv2Done []chan error
	t.Cleanup(func() {
		releaseDrain()
		srv2Cancel()
		srv2Mu.Lock()
		chans := append([]chan error(nil), srv2Done...)
		srv2Mu.Unlock()
		for _, ch := range chans {
			if err := <-ch; err != nil {
				t.Errorf("new server exit=%v", err)
			}
		}
	})

	var out2 bytes.Buffer
	err := runAnswerMatchClient(t.Context(), answerClientConfig{
		layout:   layout,
		identity: func() (answerBinaryIdentity, error) { return idNew, nil },
		startServer: func(l answerServerLayout) error {
			srv2Starts.Add(1)
			ch := make(chan error, 1)
			srv2Mu.Lock()
			srv2Done = append(srv2Done, ch)
			srv2Mu.Unlock()
			go func() {
				ch <- runAnswerServer(srv2Ctx, answerServerConfig{
					layout:   l,
					identity: func() (answerBinaryIdentity, error) { return idNew, nil },
					searchNoBld: func(context.Context, index.OnlineAnswerFeed, string, string, []string, int) ([]index.OnlineAnswer, error) {
						srv2Served.Add(1)
						return []index.OnlineAnswer{{ID: ids[1]}}, nil
					},
					lockWait:  50 * time.Millisecond,
					embedIdle: time.Hour,
					idleExit:  time.Hour,
				})
			}()
			return nil
		},
		dialTimeout: time.Second,
		respawnWait: 2 * time.Second,
	}, strings.NewReader(queryFrameLine(t, "new request", nil)), &out2, req)
	if err != nil {
		t.Fatalf("second server failed to serve while first server was draining: %v", err)
	}
	res2 := decodeMatchAnswersOutput(t, &out2)
	if len(res2.Answers) != 1 || res2.Answers[0].ID != ids[1] {
		t.Fatalf("client 2 answers=%+v want [%s]", res2.Answers, ids[1])
	}
	if srv2Starts.Load() != 1 || srv2Served.Load() != 1 {
		t.Fatalf("srv2 starts=%d served=%d, want 1/1", srv2Starts.Load(), srv2Served.Load())
	}

	select {
	case err := <-srv1Done:
		t.Fatalf("first server exited before in-flight request finished draining: %v", err)
	default:
	}

	releaseDrain()
	if err := <-client1Err; err != nil {
		t.Fatalf("in-flight client 1 failed during drain: %v", err)
	}
	res1 := decodeMatchAnswersOutput(t, &out1)
	if len(res1.Answers) != 1 || res1.Answers[0].ID != ids[0] {
		t.Fatalf("client 1 answers=%+v want [%s]", res1.Answers, ids[0])
	}
	if err := <-srv1Done; err != nil {
		t.Fatalf("first server exited with %v, want nil", err)
	}
}

func TestAnswerServerWarmCaughtUpAvoidsRebuildAndLiveWriteIsFindable(t *testing.T) {
	t.Setenv("CC_NOTES_ACTOR", "Corpus Test <corpus@example.com>")
	f := vcstest.Repo(t)
	writer := openAnswerWriter(t, f)
	first, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{
		Title: "Deploy freeze",
		Body:  "freeze deploys on Friday",
		Tags:  []string{"scope:durable"},
	})
	if err != nil {
		t.Fatal(err)
	}
	corpusDir := t.TempDir()
	layout := testAnswerServerLayout(t)
	id := answerBinaryIdentity{Path: "/test/ccx", Size: 1, MtimeNs: 1}

	var mu sync.Mutex
	var encoded []string
	emb := testAnswerEmbedder{encode: func(texts []string) [][]float32 {
		mu.Lock()
		encoded = append(encoded, texts...)
		mu.Unlock()
		vectors := make([][]float32, len(texts))
		for i := range vectors {
			vectors[i] = []float32{1, 0}
		}
		return vectors
	}}
	takeEncoded := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := append([]string(nil), encoded...)
		encoded = nil
		return out
	}

	srvCtx, srvCancel := context.WithCancel(t.Context())
	listening := make(chan struct{})
	srvErr := make(chan error, 1)
	go func() {
		srvErr <- runAnswerServer(srvCtx, answerServerConfig{
			layout:      layout,
			identity:    func() (answerBinaryIdentity, error) { return id, nil },
			newEmbedder: func(context.Context) (index.Embedder, error) { return emb, nil },
			lockWait:    answerServerLockWait,
			embedIdle:   time.Hour,
			idleExit:    time.Hour,
			onListening: func() { close(listening) },
		})
	}()
	select {
	case <-listening:
	case err := <-srvErr:
		srvCancel()
		t.Fatalf("server failed: %v", err)
	}
	defer func() {
		srvCancel()
		if err := <-srvErr; err != nil {
			t.Errorf("server exit=%v", err)
		}
	}()

	clientCfg := answerClientConfig{
		layout:      layout,
		identity:    func() (answerBinaryIdentity, error) { return id, nil },
		startServer: func(answerServerLayout) error { return errors.New("unexpected restart") },
		dialTimeout: answerServerDialTimeout,
		respawnWait: answerServerRespawnWait,
	}
	req := answerServerRequest{Repo: f.Dir, Labels: []string{"scope:durable"}, CorpusDir: corpusDir, K: 5, NoBuild: true}

	var out1 bytes.Buffer
	if err := runAnswerMatchClient(t.Context(), clientCfg, strings.NewReader(queryFrameLine(t, "deploy freeze Friday", nil)), &out1, req); err != nil {
		t.Fatal(err)
	}
	res1 := decodeMatchAnswersOutput(t, &out1)
	if len(res1.Answers) != 1 || res1.Answers[0].ID != string(first.ID) {
		t.Fatalf("initial warm answers=%+v want [%s]", res1.Answers, first.ID)
	}
	if got := takeEncoded(); len(got) != 2 {
		t.Fatalf("initial warm encoded=%q, want 1 doc + 1 query", got)
	}

	var out2 bytes.Buffer
	if err := runAnswerMatchClient(t.Context(), clientCfg, strings.NewReader(queryFrameLine(t, "deploy freeze Friday", nil)), &out2, req); err != nil {
		t.Fatal(err)
	}
	res2 := decodeMatchAnswersOutput(t, &out2)
	if len(res2.Answers) != 1 || res2.Answers[0].ID != string(first.ID) {
		t.Fatalf("caught-up warm answers=%+v want [%s]", res2.Answers, first.ID)
	}
	if got := takeEncoded(); len(got) != 1 || got[0] != "deploy freeze Friday" {
		t.Fatalf("caught-up warm encoded=%q, want only query", got)
	}

	live, _, err := writer.CreateAnswer(t.Context(), notes.AnswerSpec{
		Title: "Live rule",
		Body:  "live_resident_token policy",
		Tags:  []string{"scope:durable"},
	})
	if err != nil {
		t.Fatal(err)
	}

	var out3 bytes.Buffer
	if err := runAnswerMatchClient(t.Context(), clientCfg, strings.NewReader(queryFrameLine(t, "live_resident_token", nil)), &out3, req); err != nil {
		t.Fatal(err)
	}
	res3 := decodeMatchAnswersOutput(t, &out3)
	if len(res3.Answers) == 0 || res3.Answers[0].ID != string(live.ID) || res3.Answers[0].Title != "Live rule" || res3.Answers[0].Body != "live_resident_token policy" {
		t.Fatalf("live-write warm answers=%+v want top %s", res3.Answers, live.ID)
	}
	if got := takeEncoded(); len(got) != 2 {
		t.Fatalf("live-write warm encoded=%q, want 1 live doc + 1 query", got)
	}
}
