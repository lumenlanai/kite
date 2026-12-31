package fullrelay

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	relay "github.com/lumenlanai/kite/internal/relay"
	mcptools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/relay/schedule"
)

type Options struct {
	Relay   relay.Options
	Edition string
	Env     map[string]string
	MySQL   bool
	Plugins []ext.RelayPlugin
	Log     *zap.Logger
}

// With registers the given compositions without choosing a default edition.
func With(c ...relay.Composition) relay.Options {
	return relay.Options{Compositions: c}
}

type Relay struct {
	t         *testing.T
	relay     *relay.Relay
	probe     *relayProbe
	stop      context.CancelFunc
	closeOnce sync.Once
}

func Config(t *testing.T, opts Options) (*relay.Config, []ext.RelayPlugin, error) {
	t.Helper()
	if err := relay.ApplyOptions(opts.Relay); err != nil {
		return nil, nil, err
	}
	t.Setenv("KITE_RELAY_EDITION", opts.Edition)
	if len(opts.Edition) == 0 {
		if err := os.Unsetenv("KITE_RELAY_EDITION"); err != nil {
			t.Fatal(err)
		}
	}
	dsn := ""
	if opts.MySQL {
		dsn = relaytest.MySQLDSN(t)
	}
	t.Setenv("KITE_RELAY_DB_DSN", dsn)
	// A second relay in the same test, or a child process, inherits the directory.
	if os.Getenv(objectDirEnv) == "" {
		t.Setenv(objectDirEnv, objectDir(t))
	}
	for key, value := range opts.Env {
		t.Setenv(key, value)
	}
	return relay.Configure(opts.Edition, opts.Plugins)
}

const objectDirEnv = "KITE_RELAY_OBJECT_LOCAL_DIR"

// objectDir prefers memory-backed storage: the relay's startup probe fsyncs under a
// fixed deadline, which a busy CI disk can miss.
func objectDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/dev/shm", "kite-relay-objects-")
	if err != nil {
		return t.TempDir()
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func New(t *testing.T, opts Options) *Relay {
	t.Helper()
	cfg, plugins, err := Config(t, opts)
	if err != nil {
		t.Fatalf("fullrelay: %v", err)
	}
	probe := &relayProbe{}
	plugins = append(append([]ext.RelayPlugin(nil), plugins...), probe)
	log := opts.Log
	if log == nil {
		log = zap.NewNop()
	}
	ctx, stop := context.WithCancel(t.Context())
	instance, err := relay.New(ctx, cfg, relay.AssembleOptions{Log: log, Stop: stop, Plugins: plugins})
	if err != nil {
		stop()
		t.Fatalf("fullrelay: %v", err)
	}
	h := &Relay{t: t, relay: instance, probe: probe, stop: stop}
	t.Cleanup(h.Close)
	return h
}

type relayProbe struct {
	router    *gin.Engine
	scheduler *schedule.Scheduler
}

func (*relayProbe) Name() string                        { return "fullrelay.probe" }
func (*relayProbe) Configure(func(string) string) error { return nil }
func (*relayProbe) Migrations() (string, fs.FS)         { return "", nil }
func (p *relayProbe) MountRoutes(router ext.Router, _ ext.Middleware) {
	p.router, _ = router.(*gin.Engine)
}
func (p *relayProbe) Start(_ context.Context, host ext.Host) error {
	groups, err := ext.Require[schedule.GroupHost](host, p.Name())
	if err != nil {
		return err
	}
	groups.ScheduleGroup("fullrelay", func(s *schedule.Scheduler) error {
		p.scheduler = s
		return nil
	})
	return nil
}

func (r *Relay) Routes() gin.RoutesInfo {
	r.t.Helper()
	if r.probe.router == nil {
		r.t.Fatal("fullrelay: route tree unavailable")
	}
	return r.probe.router.Routes()
}
func (r *Relay) Schedule() []schedule.SpecView {
	r.t.Helper()
	if r.probe.scheduler == nil {
		r.t.Fatal("fullrelay: scheduler unavailable")
	}
	return r.probe.scheduler.Snapshot()
}
func (r *Relay) Catalog() []mcptools.Tool {
	return r.Host().(*relay.App).ToolCatalog()
}

const childEnv = "KITE_RELAY_TEST_CHILD"

func Subcommand(t *testing.T, args ...string) ([]byte, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	cmd.Env = append(os.Environ(), childEnv+"=1")
	stdout, err := cmd.Output()
	if ctx.Err() != nil {
		t.Fatalf("fullrelay: subcommand %q: %v", args, ctx.Err())
	}
	if err == nil {
		return stdout, 0
	}
	var exited *exec.ExitError
	if errors.As(err, &exited) {
		t.Logf("fullrelay: subcommand %q stderr: %s", args, exited.Stderr)
		return stdout, exited.ExitCode()
	}
	t.Fatalf("fullrelay: subcommand %q: %v", args, err)
	return nil, 0
}

func ServeChild(opts relay.Options) {
	if os.Getenv(childEnv) == "1" {
		relay.Run(opts)
		os.Exit(0)
	}
}

func (r *Relay) Handler() http.Handler                 { return r.relay.Handler() }
func (r *Relay) Host() ext.Host                        { return r.relay.Host() }
func (r *Relay) Client(bearer string) relaytest.Client { return relaytest.HTTP(r.Handler(), bearer) }
func (r *Relay) DB() *sql.DB {
	r.t.Helper()
	db := r.Host().DB().SqlDB()
	if db == nil {
		r.t.Fatal("fullrelay: relay has no MySQL database")
	}
	return db
}
func (r *Relay) Close() {
	r.closeOnce.Do(func() {
		r.stop()
		r.relay.Close()
	})
}
