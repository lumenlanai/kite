package relay

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/kit/addonhost"
	"github.com/lumenlanai/kite/wire"
)

type addonRunnerRequest struct {
	Source      wire.PluginSource `json:"source"`
	Prepare     wire.AddonPrepare `json:"prepare"`
	Invoke      *wire.AddonInvoke `json:"invoke"`
	Credentials json.RawMessage   `json:"credentials,omitempty"`
}

type addonRunnerResponse struct {
	Result wire.AddonResult `json:"result"`
}

type addonRunnerPrepareRequest struct {
	Source  wire.PluginSource `json:"source"`
	Prepare wire.AddonPrepare `json:"prepare"`
}

type addonRunnerPrepareResponse struct {
	Ready  *wire.AddonReady  `json:"ready,omitempty"`
	Failed *wire.AddonFailed `json:"failed,omitempty"`
}

type runnerPackage struct {
	root, digest, manifestSHA string
	specs                     map[string]addonhost.Spec
	tools                     map[string]json.RawMessage
}

type pluginRunner struct {
	app      *App
	token    string
	host     *addonhost.Host
	mu       sync.Mutex
	packages map[addonhost.Key]runnerPackage
}

func newPluginRunner(token, directory string) *pluginRunner {
	app := &App{cfg: &Config{addonDir: directory}}
	app.addons.download = addonDownloadClient()
	return &pluginRunner{app: app, token: token, host: addonhost.New(addonhost.Options{}),
		packages: make(map[addonhost.Key]runnerPackage)}
}

func (r *pluginRunner) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, req *http.Request) {
		if r.authorized(w, req) {
			w.WriteHeader(http.StatusNoContent)
		}
	})
	mux.HandleFunc("POST /v1/prepare", r.prepareHTTP)
	mux.HandleFunc("POST /v1/run", r.run)
	mux.HandleFunc("POST /v1/stop", r.stop)
	return mux
}

func (r *pluginRunner) authorized(w http.ResponseWriter, request *http.Request) bool {
	if r.token == "" || subtle.ConstantTimeCompare([]byte(r.token), []byte(bearerToken(request))) != 1 {
		w.WriteHeader(http.StatusUnauthorized)
		return false
	}
	return true
}

func addonRunnerKeyPart(value string) bool {
	return value != "" && len(value) <= 64 && value != "." && value != ".." &&
		filepath.IsLocal(value) && !strings.ContainsAny(value, "/\\:\x00")
}

func (r *pluginRunner) run(w http.ResponseWriter, req *http.Request) {
	if !r.authorized(w, req) {
		return
	}
	var input addonRunnerRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 1<<20)).Decode(&input); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	defer clear(input.Credentials)
	prep := input.Prepare
	if code := addonRunnerPrepareStatus(input.Source, prep); code != 0 {
		w.WriteHeader(code)
		return
	}
	if input.Invoke == nil || input.Invoke.ReqID == "" || input.Invoke.InstallID != prep.InstallID || input.Invoke.Version != prep.Version {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	key := addonhost.Key{InstallID: prep.InstallID, Version: prep.Version}
	pkg, err := r.prepare(req.Context(), key, prep)
	var response addonRunnerResponse
	if err == nil {
		response.Result = r.invoke(req.Context(), key, pkg, *input.Invoke, input.Credentials)
	} else {
		problem := addonPreparationProblem(err)
		response.Result = wire.AddonResult{ReqID: input.Invoke.ReqID, Code: problem.Code, RetryAfterSec: problem.RetryAfterSec}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}

func addonRunnerPrepareStatus(source wire.PluginSource, prep wire.AddonPrepare) int {
	if source != "official" || !prep.Signed {
		return http.StatusForbidden
	}
	origin, err := url.Parse(prep.Artifact.URL)
	if err != nil || !officialAddonOrigin(origin) || !addonRunnerKeyPart(prep.InstallID) ||
		!addonRunnerKeyPart(prep.Version) || prep.Name == "" || prep.PrepareID == "" ||
		!addonhost.ValidManifestSHA256(prep.ManifestSHA256) || !addonDigest(prep.Artifact.SHA256) {
		return http.StatusBadRequest
	}
	return 0
}

func (r *pluginRunner) prepareHTTP(w http.ResponseWriter, req *http.Request) {
	if !r.authorized(w, req) {
		return
	}
	var input addonRunnerPrepareRequest
	if json.NewDecoder(http.MaxBytesReader(w, req.Body, 1<<20)).Decode(&input) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	prep := input.Prepare
	if code := addonRunnerPrepareStatus(input.Source, prep); code != 0 {
		w.WriteHeader(code)
		return
	}
	pkg, err := r.prepare(req.Context(), addonhost.Key{InstallID: prep.InstallID, Version: prep.Version}, prep)
	var response addonRunnerPrepareResponse
	if err == nil {
		response.Ready = &wire.AddonReady{InstallID: prep.InstallID, PrepareID: prep.PrepareID, Version: prep.Version, Tools: pkg.tools}
	} else {
		problem := addonPreparationProblem(err)
		response.Failed = &wire.AddonFailed{InstallID: prep.InstallID, PrepareID: prep.PrepareID, Version: prep.Version,
			Code: problem.Code, RetryAfterSec: problem.RetryAfterSec}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}

func addonPreparationProblem(err error) addonProblem {
	var hostErr *addonhost.CallError
	var problem addonProblem
	switch {
	case errors.As(err, &hostErr):
		problem = addonProblem{Code: hostErr.Code, RetryAfterSec: hostErr.RetryAfterSec}
	case !errors.As(err, &problem):
		problem = addonProblem{Code: "plugin_unavailable", RetryAfterSec: 1}
	}
	if problem.Code != "plugin_unavailable" {
		problem.RetryAfterSec = 0
	}
	return problem
}

func (r *pluginRunner) prepare(ctx context.Context, key addonhost.Key, prep wire.AddonPrepare) (runnerPackage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if current, ok := r.packages[key]; ok {
		if current.digest != prep.Artifact.SHA256 || current.manifestSHA != prep.ManifestSHA256 {
			return runnerPackage{}, &addonhost.CallError{Code: "plugin_package_mismatch"}
		}
		return current, nil
	}
	artifact := addon.Artifact{URL: prep.Artifact.URL, SHA256: prep.Artifact.SHA256}
	archive, err := r.app.readAddonArtifact(ctx, artifact)
	if err != nil {
		return runnerPackage{}, err
	}
	root, err := addonhost.Unpack(ctx, archive, artifact.SHA256, filepath.Join(r.app.cfg.addonDir, "packages"))
	if err != nil {
		return runnerPackage{}, err
	}
	data := filepath.Join(r.app.cfg.addonDir, "data", key.InstallID)
	ready := false
	defer func() {
		if !ready {
			r.host.Stop(key)
			_ = os.RemoveAll(root)
		}
	}()
	if err := os.MkdirAll(data, 0700); err != nil {
		return runnerPackage{}, err
	}
	specs, err := addonhost.PackageServers(root, data, prep.Name, prep.Version, prep.ManifestSHA256)
	if err != nil || len(specs) == 0 {
		return runnerPackage{}, &addonhost.CallError{Code: "plugin_package_mismatch"}
	}
	tools := make(map[string]json.RawMessage, len(specs))
	for name, spec := range specs {
		serverKey := key
		serverKey.Server = name
		result, err := r.host.Prepare(ctx, serverKey, spec)
		if err != nil {
			return runnerPackage{}, err
		}
		tools[name] = result
	}
	pkg := runnerPackage{root: root, digest: artifact.SHA256, manifestSHA: prep.ManifestSHA256, specs: specs, tools: tools}
	r.packages[key] = pkg
	ready = true
	return pkg, nil
}

func (r *pluginRunner) invoke(ctx context.Context, key addonhost.Key, pkg runnerPackage, call wire.AddonInvoke, credentials json.RawMessage) wire.AddonResult {
	result := wire.AddonResult{ReqID: call.ReqID}
	spec, ok := pkg.specs[call.Server]
	if !ok || call.InstallID != key.InstallID || call.Version != key.Version ||
		call.TimeoutMs <= 0 || call.TimeoutMs > 45000 || call.SealedCredentials != nil {
		result.Code = "mcp_input_invalid"
		return result
	}
	key.Server = call.Server
	var meta map[string]json.RawMessage
	if json.Unmarshal(call.Meta, &meta) != nil || meta == nil {
		result.Code = "mcp_input_invalid"
		return result
	}
	if len(credentials) != 0 {
		meta["com.lumenlan.kite/credentials"] = credentials
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		result.Code = "mcp_input_invalid"
		return result
	}
	defer clear(metaJSON)
	result.Result, err = r.host.Call(ctx, key, spec, addonhost.Request{Tool: call.Tool, Arguments: call.Arguments,
		Meta: metaJSON, Timeout: time.Duration(call.TimeoutMs) * time.Millisecond})
	if err != nil {
		var hostErr *addonhost.CallError
		switch {
		case errors.As(err, &hostErr) && hostErr.Dispatched:
			result.Code = "ops_outcome_unknown"
		case errors.As(err, &hostErr):
			result.Code, result.RetryAfterSec = hostErr.Code, hostErr.RetryAfterSec
		default:
			result.Code, result.RetryAfterSec = "plugin_unavailable", 1
		}
	}
	return result
}

func (r *pluginRunner) stop(w http.ResponseWriter, req *http.Request) {
	if !r.authorized(w, req) {
		return
	}
	var input wire.AddonStop
	if json.NewDecoder(http.MaxBytesReader(w, req.Body, 4096)).Decode(&input) != nil ||
		!addonRunnerKeyPart(input.InstallID) || input.Version != "" && !addonRunnerKeyPart(input.Version) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.host.Stop(addonhost.Key{InstallID: input.InstallID, Version: input.Version})
	for key, pkg := range r.packages {
		if key.InstallID == input.InstallID && (input.Version == "" || input.Version == key.Version) {
			delete(r.packages, key)
			_ = os.RemoveAll(pkg.root)
		}
	}
	if input.Remove {
		_ = os.RemoveAll(filepath.Join(r.app.cfg.addonDir, "data", input.InstallID))
	}
	w.WriteHeader(http.StatusNoContent)
}

// RunPluginRunner starts the isolated HTTP process used for cloud plugins.
func RunPluginRunner() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	token, err := runnerToken(os.Getenv("KITE_ADDON_RUNNER_TOKEN_FILE"))
	if err != nil {
		return err
	}
	directory := os.Getenv("KITE_ADDON_DIR")
	if directory == "" {
		return errors.New("KITE_ADDON_DIR is required")
	}
	address := os.Getenv("KITE_ADDON_RUNNER_LISTEN")
	if address == "" {
		address = ":8790"
	}
	runner := newPluginRunner(token, directory)
	defer runner.host.Close()
	server := &http.Server{Addr: address, Handler: runner.routes(), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 10 * time.Second, WriteTimeout: 75 * time.Second, IdleTimeout: 30 * time.Second}
	stopServer := context.AfterFunc(ctx, func() { _ = server.Close() })
	defer stopServer()
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func runnerToken(name string) (string, error) {
	if name == "" {
		return "", errors.New("KITE_ADDON_RUNNER_TOKEN_FILE is required")
	}
	if file, err := os.Open(name); err == nil {
		defer file.Close()
		content, err := io.ReadAll(io.LimitReader(file, 4097))
		defer clear(content)
		token := strings.TrimSpace(string(content))
		if err == nil && len(content) <= 4096 && validMCPToken(token) {
			return token, nil
		}
	}
	return "", errors.New("unable to load the plugin runner token")
}

type addonRunnerClient struct {
	url, token string
	http       *http.Client
}

func (c *addonRunnerClient) post(ctx context.Context, path string, value, reply any) (bool, error) {
	body, err := json.Marshal(value)
	if err != nil {
		return false, err
	}
	defer clear(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url+path, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.GetBody = nil
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return true, err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return false, errors.New("plugin runner rejected the request")
	}
	if reply != nil {
		return true, json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(reply)
	}
	return true, nil
}

func (a *App) startAddonRunner(ctx context.Context) {
	if !a.opsEnabled() || a.cfg.addonRunnerMode == "off" {
		return
	}
	mode := a.cfg.addonRunnerMode
	client := &addonRunnerClient{http: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}}
	if mode == "url" {
		token, err := runnerToken(a.cfg.addonRunnerTokenFile)
		if err == nil && addonRunnerURL(a.cfg.addonRunnerURL) {
			client.url, client.token = strings.TrimRight(a.cfg.addonRunnerURL, "/"), token
			a.addonRunner.Store(client)
		}
		return
	}
	if mode != "child" || a.cfg.addonDir == "" {
		return
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return
	}
	address := listener.Addr().String()
	_ = listener.Close()
	binary, err := os.Executable()
	if err != nil {
		return
	}
	temporary, err := os.MkdirTemp("", "kite-addon-runner-")
	if err != nil {
		return
	}
	tokenFile := filepath.Join(temporary, "token")
	token := base64.RawURLEncoding.EncodeToString([]byte(uuid.NewString() + uuid.NewString()))
	if err := os.WriteFile(tokenFile, []byte(token), 0600); err != nil {
		_ = os.RemoveAll(temporary)
		return
	}
	cmd := exec.CommandContext(ctx, binary, "plugin-runner")
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 7 * time.Second
	cmd.Env = []string{"KITE_ADDON_DIR=" + a.cfg.addonDir, "KITE_ADDON_RUNNER_LISTEN=" + address,
		"KITE_ADDON_RUNNER_TOKEN_FILE=" + tokenFile, "PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(temporary)
		return
	}
	client.url, client.token = "http://"+address, token
	a.addonRunner.Store(client)
	go func() {
		_ = cmd.Wait()
		a.addonRunner.CompareAndSwap(client, nil)
		_ = os.RemoveAll(temporary)
	}()
}

func addonRunnerURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		(u.Path != "" && u.Path != "/") {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme != "http" {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return ip != nil && ip.IsLoopback() || u.Hostname() == "localhost" || u.Hostname() == "lumenlan-kite-plugins"
}

func (a *App) addonRunnerRequest(ctx context.Context, install addonInstall, invoke *wire.AddonInvoke, credentials json.RawMessage) (addonRunnerResponse, error) {
	var reply addonRunnerResponse
	client := a.addonRunner.Load()
	if client == nil || install.Source != "official" {
		return reply, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
	}
	prep, err := buildAddonPrepare(install, runtime.GOOS+"-"+runtime.GOARCH)
	if err != nil {
		return reply, err
	}
	if prep.PrepareID == "" {
		prep.PrepareID = invoke.ReqID
	}
	req := addonRunnerRequest{Source: install.Source, Prepare: prep, Invoke: invoke, Credentials: credentials}
	_, err = client.post(ctx, "/v1/run", req, &reply)
	return reply, err
}

func buildAddonPrepare(install addonInstall, platform string) (wire.AddonPrepare, error) {
	var artifacts []addon.Artifact
	if err := json.Unmarshal(install.ArtifactsJSON, &artifacts); err != nil {
		return wire.AddonPrepare{}, err
	}
	item, ok := addonArtifactFor(artifacts, platform)
	if !ok {
		return wire.AddonPrepare{}, addonProblem{Code: "plugin_package_mismatch"}
	}
	return wire.AddonPrepare{InstallID: install.ID, PrepareID: install.PrepareID.String, Name: install.Name, Version: install.Version,
		ManifestSHA256: strings.ToLower(install.ManifestSHA256),
		Artifact:       wire.AddonArtifact{URL: item.URL, SHA256: item.SHA256}, Signed: install.Source != "third_party"}, nil
}

func (a *App) prepareRunnerAddon(ctx context.Context, install addonInstall) (map[string]json.RawMessage, error) {
	client := a.addonRunner.Load()
	if client == nil || install.Source != "official" {
		return nil, addonProblem{Code: "runner_unavailable"}
	}
	prep, err := buildAddonPrepare(install, runtime.GOOS+"-"+runtime.GOARCH)
	if err != nil {
		return nil, err
	}
	var reply addonRunnerPrepareResponse
	if _, err := client.post(ctx, "/v1/prepare", addonRunnerPrepareRequest{Source: install.Source, Prepare: prep}, &reply); err != nil {
		return nil, addonProblem{Code: "runner_unavailable"}
	}
	if reply.Ready != nil && reply.Failed == nil && reply.Ready.InstallID == prep.InstallID &&
		reply.Ready.PrepareID == prep.PrepareID && reply.Ready.Version == prep.Version {
		return reply.Ready.Tools, nil
	}
	if reply.Failed != nil && reply.Ready == nil && reply.Failed.InstallID == prep.InstallID &&
		reply.Failed.PrepareID == prep.PrepareID && reply.Failed.Version == prep.Version && reply.Failed.Code != "" {
		return nil, addonProblem{Code: reply.Failed.Code, RetryAfterSec: reply.Failed.RetryAfterSec}
	}
	return nil, addonProblem{Code: "plugin_package_mismatch"}
}
