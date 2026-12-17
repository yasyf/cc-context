package codeexec

import (
	"context"
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/yasyf/cc-context/internal/render"
	"github.com/yasyf/cc-context/internal/workspace"
)

func fakeCatalog() *Catalog {
	return &Catalog{
		Hash: "h1",
		Servers: []ServerCatalog{{
			Spec: ServerSpec{Name: "fake", Command: "fake-mcp", Prefix: "fake"},
			Tools: []ToolInfo{
				{Server: "fake", Tool: "echo", FuncName: "fake_echo", Params: []string{"text"}, Summary: "Echoes.", ReadOnly: true},
				{Server: "fake", Tool: "boom", FuncName: "fake_boom", Summary: "Fails."},
			},
		}},
	}
}

func kwargs(kv map[string]any) Call {
	return Call{Kwargs: kv}
}

func callTool(t *testing.T, funcs map[string]HostFunc, name string, call Call) (string, error) {
	t.Helper()
	fn, ok := funcs[name]
	if !ok {
		t.Fatalf("host function %q not registered (have %v)", name, sortedKeys(funcs))
	}
	val, err := fn(context.Background(), call)
	if err != nil {
		return "", err
	}
	text, ok := val.(string)
	if !ok {
		t.Fatalf("host function %q returned %T, want string", name, val)
	}
	return text, nil
}

func sortedKeys(funcs map[string]HostFunc) []string {
	keys := make([]string, 0, len(funcs))
	for k := range funcs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func TestReflectorLazyConnect(t *testing.T) {
	t.Parallel()
	conn := newFakeConnector()
	conn.servers["fake"] = echoServer()
	r := NewReflector(conn.connect)
	t.Cleanup(func() { _ = r.Close() })

	if err := r.SetCatalog(fakeCatalog()); err != nil {
		t.Fatalf("SetCatalog: %v", err)
	}
	funcs := r.Funcs()
	if want := []string{"fake_boom", "fake_echo"}; !reflect.DeepEqual(sortedKeys(funcs), want) {
		t.Fatalf("Funcs = %v, want %v", sortedKeys(funcs), want)
	}
	if n := conn.connectCount("fake"); n != 0 {
		t.Fatalf("connects before first call = %d, want 0", n)
	}

	for range 2 {
		out, err := callTool(t, funcs, "fake_echo", kwargs(map[string]any{"text": "hi"}))
		if err != nil {
			t.Fatalf("fake_echo: %v", err)
		}
		if out != `{"text":"hi"}` {
			t.Errorf("fake_echo = %q, want %q", out, `{"text":"hi"}`)
		}
	}
	if n := conn.connectCount("fake"); n != 1 {
		t.Errorf("connects after two calls = %d, want 1", n)
	}
}

func TestReflectorConcurrentFirstCall(t *testing.T) {
	t.Parallel()
	conn := newFakeConnector()
	conn.servers["fake"] = echoServer()
	r := NewReflector(conn.connect)
	t.Cleanup(func() { _ = r.Close() })
	if err := r.SetCatalog(fakeCatalog()); err != nil {
		t.Fatalf("SetCatalog: %v", err)
	}
	fn := r.Funcs()["fake_echo"]

	const callers = 8
	var wg sync.WaitGroup
	outs := make([]string, callers)
	errs := make([]error, callers)
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			val, err := fn(context.Background(), kwargs(map[string]any{"text": "hi"}))
			if err != nil {
				errs[i] = err
				return
			}
			outs[i], _ = val.(string)
		}()
	}
	wg.Wait()

	for i := range callers {
		if errs[i] != nil {
			t.Fatalf("caller %d: %v", i, errs[i])
		}
		if want := `{"text":"hi"}`; outs[i] != want {
			t.Errorf("caller %d = %q, want %q", i, outs[i], want)
		}
	}
	if n := conn.connectCount("fake"); n != 1 {
		t.Errorf("concurrent first calls connected %d times, want 1", n)
	}
}

func TestReflectorKwargsNested(t *testing.T) {
	t.Parallel()
	conn := newFakeConnector()
	conn.servers["fake"] = echoServer()
	r := NewReflector(conn.connect)
	t.Cleanup(func() { _ = r.Close() })
	if err := r.SetCatalog(fakeCatalog()); err != nil {
		t.Fatalf("SetCatalog: %v", err)
	}

	call := kwargs(map[string]any{
		"text": "hi",
		"meta": map[string]any{"k": []any{int64(1), int64(2)}, "flag": true},
	})
	out, err := callTool(t, r.Funcs(), "fake_echo", call)
	if err != nil {
		t.Fatalf("fake_echo: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("unmarshal %q: %v", out, err)
	}
	want := map[string]any{
		"text": "hi",
		"meta": map[string]any{"k": []any{1.0, 2.0}, "flag": true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("arguments = %#v, want %#v", got, want)
	}
}

func TestReflectorErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		fn   string
		call Call
		want []string
	}{
		{
			"positional args rejected",
			"fake_echo",
			Call{Args: []any{"hi"}},
			[]string{"fake_echo takes keyword arguments only", "fake_echo(text=...)"},
		},
		{
			"IsError raised",
			"fake_boom",
			kwargs(nil),
			[]string{`tool "boom" on fake failed`, "kaboom"},
		},
	}
	conn := newFakeConnector()
	conn.servers["fake"] = echoServer()
	r := NewReflector(conn.connect)
	t.Cleanup(func() { _ = r.Close() })
	if err := r.SetCatalog(fakeCatalog()); err != nil {
		t.Fatalf("SetCatalog: %v", err)
	}
	funcs := r.Funcs()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := callTool(t, funcs, tt.fn, tt.call)
			if err == nil {
				t.Fatalf("%s = nil error, want failure", tt.fn)
			}
			for _, want := range tt.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q missing %q", err, want)
				}
			}
		})
	}
}

func TestReflectorConnectErrorLabeled(t *testing.T) {
	t.Parallel()
	conn := newFakeConnector()
	conn.fail["fake"] = true
	r := NewReflector(conn.connect)
	t.Cleanup(func() { _ = r.Close() })
	if err := r.SetCatalog(fakeCatalog()); err != nil {
		t.Fatalf("SetCatalog: %v", err)
	}

	_, err := callTool(t, r.Funcs(), "fake_echo", kwargs(map[string]any{"text": "x"}))
	if err == nil {
		t.Fatal("want connect error, got nil")
	}
	for _, want := range []string{"connect fake", "dial refused"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err, want)
		}
	}
}

func TestReflectorOrphanCleanup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	conn := newFakeConnector()
	conn.servers["fake"] = echoServer()
	conn.servers["other"] = echoServer()
	r := NewReflector(conn.connect)
	t.Cleanup(func() { _ = r.Close() })

	full := fakeCatalog()
	full.Servers = append(full.Servers, ServerCatalog{
		Spec:  ServerSpec{Name: "other", Command: "other-mcp", Prefix: "other"},
		Tools: []ToolInfo{{Server: "other", Tool: "echo", FuncName: "other_echo", Params: []string{"text"}}},
	})
	if err := r.SetCatalog(full); err != nil {
		t.Fatalf("SetCatalog: %v", err)
	}
	funcs := r.Funcs()
	for _, fn := range []string{"fake_echo", "other_echo"} {
		if _, err := callTool(t, funcs, fn, kwargs(map[string]any{"text": "x"})); err != nil {
			t.Fatalf("%s: %v", fn, err)
		}
	}

	rebuilt := &Catalog{Hash: "h2", Servers: full.Servers[1:]}
	if err := r.SetCatalog(rebuilt); err != nil {
		t.Fatalf("SetCatalog rebuild: %v", err)
	}
	if _, ok := r.Funcs()["fake_echo"]; ok {
		t.Error("fake_echo still registered after its server dropped out")
	}
	if err := conn.session(t, "fake", 0).Ping(ctx, nil); err == nil {
		t.Error("dropped server's session still alive, want closed")
	}
	if err := conn.session(t, "other", 0).Ping(ctx, nil); err != nil {
		t.Errorf("surviving server's session closed: %v", err)
	}

	if err := r.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := conn.session(t, "other", 0).Ping(ctx, nil); err == nil {
		t.Error("session still alive after Close")
	}
}

func TestReflectorSigs(t *testing.T) {
	t.Parallel()
	r := NewReflector(nil)
	if err := r.SetCatalog(fakeCatalog()); err != nil {
		t.Fatalf("SetCatalog: %v", err)
	}
	want := []ToolSig{
		{Name: "fake_echo", Signature: "fake_echo(text=...)", Summary: "[fake] Echoes."},
		{Name: "fake_boom", Signature: "fake_boom() [writes]", Summary: "[fake] Fails."},
	}
	if got := r.Sigs(); !reflect.DeepEqual(got, want) {
		t.Errorf("Sigs = %+v, want %+v", got, want)
	}
}

func TestReflectorSnapshotIsolatesConcurrentSessionsAndKeysByContext(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	connects := map[string]int{}
	connect := func(ctx context.Context, spec ServerSpec) (*mcp.ClientSession, error) {
		tag := workspace.DeclaredFrom(ctx) + "|" + render.Getenv(ctx, "SESSION_TAG")
		mu.Lock()
		connects[spec.Name+":"+tag]++
		mu.Unlock()

		s := mcp.NewServer(&mcp.Implementation{Name: spec.Name, Version: "test"}, nil)
		s.AddTool(&mcp.Tool{
			Name:        "whoami",
			Description: "Returns connect context tag.",
			InputSchema: objSchema(map[string]any{}),
		}, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return textResult(tag), nil
		})
		ct, st := mcp.NewInMemoryTransports()
		if _, err := s.Connect(ctx, st, nil); err != nil {
			return nil, err
		}
		client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "test"}, nil)
		return client.Connect(ctx, ct, nil)
	}

	r := NewReflector(connect)
	t.Cleanup(func() { _ = r.Close() })

	ctxA := workspace.WithRoot(render.WithEnv(t.Context(), "SESSION_TAG=A"), "/repo/a")
	ctxB := workspace.WithRoot(render.WithEnv(t.Context(), "SESSION_TAG=B"), "/repo/b")

	catA := &Catalog{
		Hash: "a",
		Servers: []ServerCatalog{
			{
				Spec:  ServerSpec{Name: "shared", Command: "shared-mcp", Prefix: "shared"},
				Tools: []ToolInfo{{Server: "shared", Tool: "whoami", FuncName: "shared_whoami", ReadOnly: true}},
			},
			{
				Spec:  ServerSpec{Name: "onlya", Command: "a-mcp", Prefix: "onlya"},
				Tools: []ToolInfo{{Server: "onlya", Tool: "whoami", FuncName: "onlya_whoami", ReadOnly: true}},
			},
		},
	}
	catB := &Catalog{
		Hash: "b",
		Servers: []ServerCatalog{
			{
				Spec:  ServerSpec{Name: "shared", Command: "shared-mcp", Prefix: "shared"},
				Tools: []ToolInfo{{Server: "shared", Tool: "whoami", FuncName: "shared_whoami", ReadOnly: true}},
			},
			{
				Spec:  ServerSpec{Name: "onlyb", Command: "b-mcp", Prefix: "onlyb"},
				Tools: []ToolInfo{{Server: "onlyb", Tool: "whoami", FuncName: "onlyb_whoami", ReadOnly: true}},
			},
		},
	}

	snapA, err := r.snapshot(ctxA, catA)
	if err != nil {
		t.Fatalf("snapshot A: %v", err)
	}
	defer func() { _ = snapA.Release() }()

	snapB, err := r.snapshot(ctxB, catB)
	if err != nil {
		t.Fatalf("snapshot B: %v", err)
	}
	defer func() { _ = snapB.Release() }()

	funcsA := snapA.Funcs()
	funcsB := snapB.Funcs()
	if want := []string{"onlya_whoami", "shared_whoami"}; !reflect.DeepEqual(sortedKeys(funcsA), want) {
		t.Fatalf("snapA funcs = %v, want %v", sortedKeys(funcsA), want)
	}
	if want := []string{"onlyb_whoami", "shared_whoami"}; !reflect.DeepEqual(sortedKeys(funcsB), want) {
		t.Fatalf("snapB funcs = %v, want %v", sortedKeys(funcsB), want)
	}

	valA, err := funcsA["shared_whoami"](ctxA, Call{})
	if err != nil || valA != "/repo/a|A" {
		t.Fatalf("snapA shared_whoami = (%v, %v), want /repo/a|A", valA, err)
	}
	valB, err := funcsB["shared_whoami"](ctxB, Call{})
	if err != nil || valB != "/repo/b|B" {
		t.Fatalf("snapB shared_whoami = (%v, %v), want /repo/b|B", valB, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if connects["shared:/repo/a|A"] != 1 || connects["shared:/repo/b|B"] != 1 {
		t.Fatalf("connects = %v, want 1 per caller context", connects)
	}
}

func TestReflectorDefersCloseUntilLastBorrowerReleases(t *testing.T) {
	t.Parallel()

	makeSlowServer := func(entered, release chan struct{}) *mcp.Server {
		var once sync.Once
		s := mcp.NewServer(&mcp.Implementation{Name: "slow", Version: "test"}, nil)
		s.AddTool(&mcp.Tool{
			Name:        "run",
			Description: "Blocks until released.",
			InputSchema: objSchema(map[string]any{}),
		}, func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			once.Do(func() { close(entered) })
			select {
			case <-release:
				return textResult("done"), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
		return s
	}

	slowCatalog := &Catalog{
		Hash: "slow",
		Servers: []ServerCatalog{{
			Spec:  ServerSpec{Name: "slow", Command: "slow-mcp", Prefix: "slow"},
			Tools: []ToolInfo{{Server: "slow", Tool: "run", FuncName: "slow_run"}},
		}},
	}
	emptyCatalog := &Catalog{Hash: "empty"}

	t.Run("snapshot replacement", func(t *testing.T) {
		t.Parallel()
		entered := make(chan struct{})
		release := make(chan struct{})
		conn := newFakeConnector()
		conn.servers["slow"] = makeSlowServer(entered, release)

		r := NewReflector(conn.connect)
		t.Cleanup(func() { _ = r.Close() })

		ctx := workspace.WithRoot(t.Context(), "/repo/slow")
		snap1, err := r.snapshot(ctx, slowCatalog)
		if err != nil {
			t.Fatalf("snapshot1: %v", err)
		}

		resCh := make(chan string, 1)
		errCh := make(chan error, 1)
		go func() {
			val, callErr := snap1.Funcs()["slow_run"](ctx, Call{})
			if callErr != nil {
				errCh <- callErr
				return
			}
			resCh <- val.(string)
		}()

		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("slow_run did not enter server")
		}

		snap2, err := r.snapshot(ctx, emptyCatalog)
		if err != nil {
			t.Fatalf("snapshot2: %v", err)
		}
		defer func() { _ = snap2.Release() }()

		if err := conn.session(t, "slow", 0).Ping(ctx, nil); err != nil {
			t.Fatalf("retired session closed while in-flight call and snapshot still held it: %v", err)
		}

		close(release)
		select {
		case callErr := <-errCh:
			t.Fatalf("in-flight slow_run failed: %v", callErr)
		case got := <-resCh:
			if got != "done" {
				t.Fatalf("in-flight slow_run = %q, want done", got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("in-flight slow_run did not finish")
		}

		if err := conn.session(t, "slow", 0).Ping(ctx, nil); err != nil {
			t.Fatalf("retired session closed before snapshot1 released: %v", err)
		}

		if err := snap1.Release(); err != nil {
			t.Fatalf("snap1.Release: %v", err)
		}
		if err := conn.session(t, "slow", 0).Ping(ctx, nil); err == nil {
			t.Fatal("retired session still alive after last borrower released")
		}
	})

	t.Run("SetCatalog replacement", func(t *testing.T) {
		t.Parallel()
		entered := make(chan struct{})
		release := make(chan struct{})
		conn := newFakeConnector()
		conn.servers["slow"] = makeSlowServer(entered, release)

		r := NewReflector(conn.connect)
		t.Cleanup(func() { _ = r.Close() })

		if err := r.SetCatalog(slowCatalog); err != nil {
			t.Fatalf("SetCatalog(slow): %v", err)
		}

		resCh := make(chan string, 1)
		errCh := make(chan error, 1)
		go func() {
			val, callErr := r.Funcs()["slow_run"](t.Context(), Call{})
			if callErr != nil {
				errCh <- callErr
				return
			}
			resCh <- val.(string)
		}()

		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("slow_run did not enter server")
		}

		if err := r.SetCatalog(emptyCatalog); err != nil {
			t.Fatalf("SetCatalog(empty): %v", err)
		}
		if err := conn.session(t, "slow", 0).Ping(t.Context(), nil); err != nil {
			t.Fatalf("retired session closed while in-flight call held it: %v", err)
		}

		close(release)
		select {
		case callErr := <-errCh:
			t.Fatalf("in-flight slow_run failed: %v", callErr)
		case got := <-resCh:
			if got != "done" {
				t.Fatalf("in-flight slow_run = %q, want done", got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("in-flight slow_run did not finish")
		}

		if err := conn.session(t, "slow", 0).Ping(t.Context(), nil); err == nil {
			t.Fatal("retired session still alive after in-flight call released")
		}
	})
}
