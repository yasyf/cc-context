package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/yasyf/cc-notes/notes"
	"github.com/yasyf/daemonkit/durable"
	"github.com/yasyf/daemonkit/paths"

	"github.com/yasyf/cc-context/internal/semsearch/embed"
	"github.com/yasyf/cc-context/internal/semsearch/engine"
	"github.com/yasyf/cc-context/internal/semsearch/index"
)

const (
	answerServerAgentName    = "ccx-answers"
	answerServerSunPathBytes = 104

	answerServerLockWait     = 50 * time.Millisecond
	answerServerDialTimeout  = 1500 * time.Millisecond
	answerDialBackoffInitial = 5 * time.Millisecond
	answerDialBackoffMax     = 50 * time.Millisecond
	answerServerRespawnWait  = 100 * time.Millisecond
	answerEmbedIdleTimeout   = 15 * time.Minute
	answerServerIdleTimeout  = 30 * time.Minute
)

type answerServerLayout struct {
	root string
}

var answerServerLayoutDefault = func() answerServerLayout {
	return answerServerLayout{root: paths.Agent(answerServerAgentName).StateDir()}
}

func (l answerServerLayout) socket() (string, error) {
	socket := filepath.Join(l.root, "daemon.sock")
	if len(socket) >= answerServerSunPathBytes {
		return "", fmt.Errorf("match-answers: socket path is %d bytes; sun_path fits %d: %q", len(socket), answerServerSunPathBytes-1, socket)
	}
	return socket, nil
}

func (l answerServerLayout) serveLockPath() string {
	return filepath.Join(l.root, "locks", "serve.lock")
}

func (l answerServerLayout) logPath() string {
	return filepath.Join(l.root, "daemon.log")
}

func (l answerServerLayout) ensure() error {
	if !filepath.IsAbs(l.root) || filepath.Clean(l.root) != l.root {
		return fmt.Errorf("match-answers: layout root %q is not a clean absolute path", l.root)
	}
	for _, dir := range []string{l.root, filepath.Dir(l.serveLockPath())} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("match-answers: create %s: %w", dir, err)
		}
	}
	if err := os.Chmod(l.root, 0o700); err != nil { //nolint:gosec // G302: state root is a directory; owner needs search bit
		return fmt.Errorf("match-answers: make %s private: %w", l.root, err)
	}
	return nil
}

type answerBinaryIdentity struct {
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	MtimeNs int64  `json:"mtime_ns"`
}

func currentAnswerBinaryIdentity() (answerBinaryIdentity, error) {
	exe, err := os.Executable()
	if err != nil {
		return answerBinaryIdentity{}, err
	}
	resolved, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return answerBinaryIdentity{}, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return answerBinaryIdentity{}, err
	}
	return answerBinaryIdentity{
		Path:    resolved,
		Size:    info.Size(),
		MtimeNs: info.ModTime().UnixNano(),
	}, nil
}

type answerServerRequest struct {
	Identity  answerBinaryIdentity `json:"identity"`
	Repo      string               `json:"repo"`
	Program   string               `json:"program,omitempty"`
	Branch    string               `json:"branch,omitempty"`
	Labels    []string             `json:"labels,omitempty"`
	CorpusDir string               `json:"corpus_dir"`
	K         int                  `json:"k"`
	NoBuild   bool                 `json:"no_build,omitempty"`
}

type answerServerControl struct {
	Type  string `json:"type"`
	Error string `json:"error,omitempty"`
}

func writeAnswerServerControl(w io.Writer, typ, msg string) error {
	return json.NewEncoder(w).Encode(answerServerControl{Type: typ, Error: msg})
}

type answerEmbedder struct {
	provider func(context.Context) (index.Embedder, error)

	mu  sync.Mutex
	emb index.Embedder
}

func (e *answerEmbedder) get(ctx context.Context) (index.Embedder, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.emb != nil {
		return e.emb, nil
	}
	emb, err := e.provider(ctx)
	if err != nil {
		return nil, err
	}
	e.emb = emb
	return emb, nil
}

func (e *answerEmbedder) releaseIdle(ctx context.Context, cutoff time.Time) (bool, error) {
	e.mu.Lock()
	emb := e.emb
	e.mu.Unlock()
	releaser, ok := emb.(interface {
		ReleaseIdle(context.Context, time.Time) (bool, error)
	})
	if !ok {
		return false, nil
	}
	return releaser.ReleaseIdle(ctx, cutoff)
}

func (e *answerEmbedder) close(ctx context.Context) error {
	e.mu.Lock()
	emb := e.emb
	e.emb = nil
	e.mu.Unlock()
	closer, ok := emb.(interface {
		Close(context.Context) error
	})
	if !ok {
		return nil
	}
	return closer.Close(ctx)
}

type answerServerConfig struct {
	layout      answerServerLayout
	identity    func() (answerBinaryIdentity, error)
	newEmbedder func(context.Context) (index.Embedder, error)
	search      answerMatchSearcher
	searchNoBld answerMatchSearcher
	lockWait    time.Duration
	embedIdle   time.Duration
	idleExit    time.Duration
	onListening func()
}

func defaultAnswerServerConfig() answerServerConfig {
	return answerServerConfig{
		layout:   answerServerLayoutDefault(),
		identity: currentAnswerBinaryIdentity,
		newEmbedder: func(ctx context.Context) (index.Embedder, error) {
			return embed.New(ctx, embed.CodePin)
		},
		lockWait:  answerServerLockWait,
		embedIdle: answerEmbedIdleTimeout,
		idleExit:  answerServerIdleTimeout,
	}
}

func newMatchAnswersServeCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "serve",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runAnswerServer(cmd.Context(), defaultAnswerServerConfig())
		},
	}
}

type answerServer struct {
	cfg      answerServerConfig
	identity answerBinaryIdentity
	listener net.Listener
	lock     *durable.Lock
	embedder *answerEmbedder
	cache    *index.OnlineAnswerCache

	active     atomic.Int64
	activityCh chan struct{}
	retiring   atomic.Bool
	retireOnce sync.Once
	retireErr  error
	retired    chan struct{}
	acceptDone chan struct{}
	inFlight   sync.WaitGroup
}

func runAnswerServer(ctx context.Context, cfg answerServerConfig) error {
	socket, err := cfg.layout.socket()
	if err != nil {
		return err
	}
	if err := cfg.layout.ensure(); err != nil {
		return err
	}
	id, err := cfg.identity()
	if err != nil {
		return err
	}
	lockCtx, cancelLock := context.WithTimeout(ctx, cfg.lockWait)
	lock, err := durable.AcquireLock(lockCtx, cfg.layout.serveLockPath())
	cancelLock()
	if errors.Is(err, durable.ErrLockBusy) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := os.Remove(socket); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return errors.Join(err, lock.Close())
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "unix", socket)
	if err != nil {
		return errors.Join(err, lock.Close())
	}
	if err := os.Chmod(socket, 0o600); err != nil {
		return errors.Join(err, listener.Close(), lock.Close())
	}
	s := &answerServer{
		cfg:        cfg,
		identity:   id,
		listener:   listener,
		lock:       lock,
		embedder:   &answerEmbedder{provider: cfg.newEmbedder},
		cache:      index.NewOnlineAnswerCache(),
		activityCh: make(chan struct{}, 1),
		retired:    make(chan struct{}),
		acceptDone: make(chan struct{}),
	}
	if cfg.onListening != nil {
		cfg.onListening()
	}
	return s.serve(ctx)
}

func (s *answerServer) touchActivity() {
	select {
	case s.activityCh <- struct{}{}:
	default:
	}
}

func (s *answerServer) retire() {
	s.retireOnce.Do(func() {
		s.retiring.Store(true)
		_ = s.listener.Close()
		s.retireErr = s.lock.Close()
		close(s.retired)
	})
}

func (s *answerServer) serve(ctx context.Context) error {
	handlerCtx, handlerCancel := context.WithCancel(context.WithoutCancel(ctx))
	stopCancel := context.AfterFunc(ctx, handlerCancel)
	defer stopCancel()
	defer handlerCancel()

	go s.accept(handlerCtx)

	var (
		embedTimer *time.Timer
		embedCh    <-chan time.Time
		exitTimer  *time.Timer
		exitCh     <-chan time.Time
		idleSince  time.Time
	)
	resetTimers := func() {
		if embedTimer != nil {
			embedTimer.Stop()
			embedTimer = nil
			embedCh = nil
		}
		if exitTimer != nil {
			exitTimer.Stop()
			exitTimer = nil
			exitCh = nil
		}
		if s.active.Load() > 0 {
			return
		}
		idleSince = time.Now()
		if s.cfg.embedIdle > 0 {
			embedTimer = time.NewTimer(s.cfg.embedIdle)
			embedCh = embedTimer.C
		}
		if s.cfg.idleExit > 0 {
			exitTimer = time.NewTimer(s.cfg.idleExit)
			exitCh = exitTimer.C
		}
	}
	resetTimers()
	defer func() {
		if embedTimer != nil {
			embedTimer.Stop()
		}
		if exitTimer != nil {
			exitTimer.Stop()
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return s.shutdown(ctx, handlerCancel, false)
		case <-s.retired:
			return s.shutdown(ctx, handlerCancel, true)
		case <-s.activityCh:
			resetTimers()
		case <-embedCh:
			embedTimer = nil
			embedCh = nil
			select {
			case <-s.activityCh:
				resetTimers()
				continue
			default:
			}
			if s.active.Load() == 0 {
				if released, err := s.embedder.releaseIdle(handlerCtx, idleSince); err == nil && released {
					debug.FreeOSMemory()
				}
			}
		case <-exitCh:
			exitTimer = nil
			exitCh = nil
			select {
			case <-s.activityCh:
				resetTimers()
				continue
			default:
			}
			if s.active.Load() == 0 {
				return s.shutdown(ctx, handlerCancel, true)
			}
		}
	}
}

func (s *answerServer) shutdown(ctx context.Context, handlerCancel context.CancelFunc, drain bool) error {
	s.retire()
	if !drain {
		handlerCancel()
	}
	<-s.acceptDone
	s.inFlight.Wait()
	handlerCancel()
	closeCtx := context.WithoutCancel(ctx)
	return errors.Join(s.embedder.close(closeCtx), s.cache.Close(), s.retireErr)
}

func (s *answerServer) accept(ctx context.Context) {
	defer close(s.acceptDone)
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				s.retire()
			}
			return
		}
		if s.retiring.Load() {
			_ = conn.Close()
			continue
		}
		s.active.Add(1)
		s.touchActivity()
		s.inFlight.Add(1)
		go s.handleConn(ctx, conn)
	}
}

func (s *answerServer) handleConn(ctx context.Context, conn net.Conn) {
	defer func() {
		_ = conn.Close()
		s.active.Add(-1)
		s.touchActivity()
		s.inFlight.Done()
	}()
	stopClose := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopClose()

	br := bufio.NewReader(conn)
	line, err := br.ReadBytes('\n')
	if err != nil {
		return
	}
	var req answerServerRequest
	if err := json.Unmarshal(line, &req); err != nil {
		_ = writeAnswerServerControl(conn, "error", fmt.Sprintf("decode match-answers request: %v", err))
		return
	}
	if req.Identity != s.identity {
		s.retire()
		_ = writeAnswerServerControl(conn, "outdated", "")
		return
	}
	filter := notes.AnswerCorpusFilter{
		Program:  req.Program,
		Branch:   req.Branch,
		Labels:   req.Labels,
		CacheDir: req.CorpusDir,
	}
	if err := runAnswerMatchWith(ctx, br, conn, req.Repo, filter, req.K, s.searcher(req.NoBuild)); err != nil {
		_ = writeAnswerServerControl(conn, "error", err.Error())
	}
}

func (s *answerServer) searcher(noBuild bool) answerMatchSearcher {
	if noBuild {
		if s.cfg.searchNoBld != nil {
			return s.cfg.searchNoBld
		}
		return func(ctx context.Context, corpus index.OwnedAnswerCorpus, root, query string, excluded []string, k int) ([]string, error) {
			if len(corpus.Documents) == 0 || len(corpus.Documents) > engine.MaxNoBuildSyncDelta {
				has, err := index.HasOnlineAnswers(root)
				if err != nil || !has {
					return nil, err
				}
			}
			emb, err := s.embedder.get(ctx)
			if err != nil {
				return nil, err
			}
			return engine.MatchAnswersNoBuildCached(ctx, s.cache, emb, corpus, root, query, excluded, k)
		}
	}
	if s.cfg.search != nil {
		return s.cfg.search
	}
	return func(ctx context.Context, corpus index.OwnedAnswerCorpus, root, query string, excluded []string, k int) ([]string, error) {
		if len(corpus.Documents) == 0 {
			has, err := index.HasOnlineAnswers(root)
			if err != nil || !has {
				return nil, err
			}
		}
		emb, err := s.embedder.get(ctx)
		if err != nil {
			return nil, err
		}
		return engine.MatchAnswersCached(ctx, s.cache, emb, corpus, root, query, excluded, k)
	}
}

type answerClientConfig struct {
	layout      answerServerLayout
	identity    func() (answerBinaryIdentity, error)
	startServer func(answerServerLayout) error
	dialTimeout time.Duration
	respawnWait time.Duration
}

func defaultAnswerClientConfig() answerClientConfig {
	return answerClientConfig{
		layout:      answerServerLayoutDefault(),
		identity:    currentAnswerBinaryIdentity,
		startServer: launchDetachedAnswerServer,
		dialTimeout: answerServerDialTimeout,
		respawnWait: answerServerRespawnWait,
	}
}

func launchDetachedAnswerServer(layout answerServerLayout) error {
	if err := layout.ensure(); err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer func() { _ = devNull.Close() }()
	logFile, err := os.OpenFile(layout.logPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // G304: fixed daemon log path inside per-user state dir
	if err != nil {
		return err
	}
	defer func() { _ = logFile.Close() }()

	cmd := exec.Command(exe, "code", "match-answers", "serve") //nolint:gosec // G204: exe is the current process executable resolved via os.Executable
	cmd.Dir = layout.root
	cmd.Stdin = devNull
	cmd.Stdout = devNull
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

func runAnswerMatchViaServer(ctx context.Context, input io.Reader, output io.Writer, repo string, filter notes.AnswerCorpusFilter, k int, noBuild bool) error {
	return runAnswerMatchClient(ctx, defaultAnswerClientConfig(), input, output, answerServerRequest{
		Repo:      repo,
		Program:   filter.Program,
		Branch:    filter.Branch,
		Labels:    filter.Labels,
		CorpusDir: filter.CacheDir,
		K:         k,
		NoBuild:   noBuild,
	})
}

func runAnswerMatchClient(ctx context.Context, cfg answerClientConfig, input io.Reader, output io.Writer, req answerServerRequest) error {
	socket, err := cfg.layout.socket()
	if err != nil {
		return err
	}
	id, err := cfg.identity()
	if err != nil {
		return err
	}
	req.Identity = id
	header, err := json.Marshal(req)
	if err != nil {
		return err
	}
	header = append(header, '\n')

	deadline := time.Now().Add(cfg.dialTimeout)
	var (
		conn          *net.UnixConn
		stopConnClose func() bool
		br            *bufio.Reader
		firstLine     []byte
		lastSpawn     time.Time
		backoff       = answerDialBackoffInitial
	)
	spawn := func() error {
		lastSpawn = time.Now()
		return cfg.startServer(cfg.layout)
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		c, dialErr := dialAnswerUnix(ctx, socket, deadline)
		if dialErr != nil {
			if time.Now().After(deadline) {
				return fmt.Errorf("match-answers: connect to answer server %s: %w", socket, dialErr)
			}
			if lastSpawn.IsZero() || time.Since(lastSpawn) >= cfg.respawnWait {
				if err := spawn(); err != nil {
					return fmt.Errorf("match-answers: start answer server: %w", err)
				}
			}
			if err := sleepContext(ctx, backoff, deadline); err != nil {
				return err
			}
			backoff = min(2*backoff, answerDialBackoffMax)
			continue
		}

		stopClose := context.AfterFunc(ctx, func() { _ = c.Close() })
		if _, writeErr := c.Write(header); writeErr != nil {
			stopClose()
			_ = c.Close()
			if time.Now().After(deadline) {
				return fmt.Errorf("match-answers: write request header: %w", writeErr)
			}
			if err := sleepContext(ctx, backoff, deadline); err != nil {
				return err
			}
			backoff = min(2*backoff, answerDialBackoffMax)
			continue
		}

		if err := c.SetReadDeadline(deadline); err != nil {
			stopClose()
			_ = c.Close()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return fmt.Errorf("match-answers: set handshake read deadline: %w", err)
		}
		reader := bufio.NewReader(c)
		line, readErr := reader.ReadBytes('\n')
		if readErr != nil && len(line) == 0 {
			stopClose()
			_ = c.Close()
			if err := ctx.Err(); err != nil {
				return err
			}
			if errors.Is(readErr, os.ErrDeadlineExceeded) || !time.Now().Before(deadline) {
				return fmt.Errorf("match-answers: read handshake: %w", readErr)
			}
			if lastSpawn.IsZero() || time.Since(lastSpawn) >= cfg.respawnWait {
				if err := spawn(); err != nil {
					return fmt.Errorf("match-answers: start answer server: %w", err)
				}
			}
			if err := sleepContext(ctx, backoff, deadline); err != nil {
				return err
			}
			backoff = min(2*backoff, answerDialBackoffMax)
			continue
		}

		var ctrl answerServerControl
		if err := json.Unmarshal(line, &ctrl); err != nil {
			stopClose()
			_ = c.Close()
			return fmt.Errorf("match-answers: decode server frame: %w", err)
		}
		switch ctrl.Type {
		case "outdated":
			stopClose()
			_ = c.Close()
			if time.Now().After(deadline) {
				return fmt.Errorf("match-answers: answer server outdated past dial bound")
			}
			if err := spawn(); err != nil {
				return fmt.Errorf("match-answers: restart answer server: %w", err)
			}
			backoff = answerDialBackoffInitial
			if err := sleepContext(ctx, backoff, deadline); err != nil {
				return err
			}
			continue
		case "error":
			stopClose()
			_ = c.Close()
			return errors.New(ctrl.Error)
		case "ready":
			conn = c
			stopConnClose = stopClose
			br = reader
			firstLine = line
		default:
			stopClose()
			_ = c.Close()
			return fmt.Errorf("match-answers: unexpected server frame %q", ctrl.Type)
		}
		break
	}
	defer stopConnClose()
	defer func() { _ = conn.Close() }()

	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("match-answers: clear handshake read deadline: %w", err)
	}

	if _, err := output.Write(firstLine); err != nil {
		return err
	}

	var stdinEmpty atomic.Bool
	go func() {
		data, readErr := bufio.NewReader(input).ReadBytes('\n')
		if len(data) > 0 {
			_, _ = conn.Write(data)
		} else if errors.Is(readErr, io.EOF) {
			stdinEmpty.Store(true)
		}
		_ = conn.CloseWrite()
	}()

	secondLine, readErr := br.ReadBytes('\n')
	if errors.Is(readErr, io.EOF) && len(secondLine) == 0 {
		if stdinEmpty.Load() {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return io.ErrUnexpectedEOF
	}
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		if err := ctx.Err(); err != nil {
			return err
		}
		return readErr
	}
	var ctrl answerServerControl
	if err := json.Unmarshal(secondLine, &ctrl); err != nil {
		return fmt.Errorf("match-answers: decode result frame: %w", err)
	}
	switch ctrl.Type {
	case "error":
		return errors.New(ctrl.Error)
	case "result":
		_, err := output.Write(secondLine)
		return err
	default:
		return fmt.Errorf("match-answers: unexpected server frame %q", ctrl.Type)
	}
}

func dialAnswerUnix(ctx context.Context, socket string, deadline time.Time) (*net.UnixConn, error) {
	dialCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(dialCtx, "unix", socket)
	if err != nil {
		return nil, err
	}
	return conn.(*net.UnixConn), nil
}

func sleepContext(ctx context.Context, d time.Duration, deadline time.Time) error {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return nil
	}
	if d > remaining {
		d = remaining
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
