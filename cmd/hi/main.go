package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mars-base/hi/pkg/config"
	"github.com/mars-base/hi/pkg/logx"
	"github.com/mars-base/hi/pkg/proxy"
)

const usage = `hi — Claude Code multi-backend proxy

Usage:
  hi [command]

Commands:
  (bare)      Launch proxy + Claude Code (same as launch)
  launch      Start proxy and launch Claude Code
  proxy       Start proxy server only
  agent, cc   Attach Claude Code to an existing proxy
  status      Show configuration and proxy status
  init-config  Initialize ~/.hi/config.yaml (auto-detect from settings.json)
  statusline  Claude Code status line (model injection)
  version     Print version

Options:
  -b, --backend <name>   Backend to use (default: deepseek)
  -p, --port <port>      Proxy port (default: 18799)
  -H, --host <host>      Proxy listen host (default: 127.0.0.1; use 0.0.0.0 to listen on all interfaces)
  --proxy-host <host>    Host advertised to Claude Code as ANTHROPIC_BASE_URL (default: 127.0.0.1; set a routable IP so clients on other machines can reach the proxy)
  --log-level <level>    debug | info | warn | error (default: info)
  --log-file <path>      Write logs to file (default: ~/.hi/logs/hi.log)
  --preserve-statusline  Keep the existing statusLine command (don't replace with hi)
  -y, --yolo, --dangerously-skip-permissions
                         Pass --dangerously-skip-permissions to Claude Code (hi cc / agent / launch)

Examples:
  hi                                              # Launch proxy + Claude Code
  hi launch --backend claude --log-level debug    # Launch with Claude, debug logging
  hi cc                                           # Attach agent to existing proxy
  hi cc -y                                        # Attach agent with --dangerously-skip-permissions
  hi agent --backend deepseek                     # Attach with custom backend
  hi proxy --log-file /tmp/hi.log                 # Proxy only, log to file
  hi status                                       # Show config
`

var (
	logFile  string
	logLevel = "info"
	version  = "dev"
)

// claudeTierModels are the canonical Claude model names injected into
// Claude Code's environment at launch. Regardless of the active backend,
// Claude Code always sees the real Claude model tiers; the proxy then maps
// them to the backend's actual model names (MapModel) and maps them back
// (reverseModelMap) on the response path.
var claudeTierModels = struct {
	Opus   string
	Sonnet string
	Haiku  string
}{
	Opus:   "claude-opus-5",
	Sonnet: "claude-sonnet-5",
	Haiku:  "claude-haiku-4-5-20251001",
}

func main() {
	if len(os.Args) >= 2 {
		switch os.Args[1] {
		case "launch", "agent", "cc":
			checkClaude()
			initLogging()
			if os.Args[1] == "launch" {
				cmdLaunch()
			} else {
				cmdAgent()
			}
		case "proxy":
			initLogging()
			cmdProxy()
		case "status":
			cmdStatus()
		case "statusline":
			cmdStatusline()
		case "init-config":
			cmdInitConfig()
		case "version", "--version", "-V":
			fmt.Println("hi " + version)
		case "help", "--help", "-h":
			fmt.Print(usage)
		default:
			fmt.Fprintf(os.Stderr, "Unknown command: %s\n\n%s", os.Args[1], usage)
			os.Exit(1)
		}
	} else {
		checkClaude()
		initLogging()
		cmdLaunch()
	}
}

func checkClaude() {
	if _, err := exec.LookPath("claude"); err != nil {
		fmt.Fprintf(os.Stderr, "hi: Claude Code not found in PATH. Is it installed? https://code.claude.com/docs/en/quickstart\n")
		os.Exit(1)
	}
}

func initLogging() {
	if logFile == "" {
		logFile = parseLogFile()
	}
	if lf := parseLogLevelFlag(); lf != "" {
		logLevel = lf
	}
	if logFile == "" {
		home, _ := os.UserHomeDir()
		logFile = filepath.Join(home, ".hi", "logs", "hi.log")
	}

	if err := logx.Init(logFile, logx.LevelStr(logLevel)); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: failed to init log file %s: %v\n", logFile, err)
	}
}

func cmdStatus() {
	cfgPath, _ := config.Path()
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to load config: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("Config:  %s\n", cfgPath)

	if !config.CCMissing() {
		home, _ := os.UserHomeDir()
		ccSettings := filepath.Join(home, ".claude", "settings.json")
		fmt.Printf("Claude:  detected at %s\n", ccSettings)
	}

	fmt.Printf("Proxy:   http://%s:%d\n", cfg.ProxyHost, cfg.ProxyPort)
	fmt.Printf("Active:  %s\n", cfg.ActiveBackend)
	if cfg.Yolo {
		fmt.Println("Yolo:    true (--dangerously-skip-permissions)")
	}
	if lf := logx.FilePath(); lf != "" {
		fmt.Printf("Log:     %s (level=%s)\n", lf, logLevel)
	}
	fmt.Println("Backends:")
	for name := range cfg.Backends {
		marker := " "
		if name == cfg.ActiveBackend {
			marker = "*"
		}
		fmt.Printf("  %s %s\n", marker, name)
	}
}

// cmdInitConfig initializes ~/.hi/config.yaml, auto-detecting values from
// ~/.claude/settings.json if present.
func cmdInitConfig() {
	cfgPath, _ := config.Path()

	// Check if config already exists.
	if _, err := os.Stat(cfgPath); err == nil {
		fmt.Fprintf(os.Stderr, "Config already exists at %s\n", cfgPath)
		fmt.Fprintf(os.Stderr, "Delete it first if you want to reinitialize: rm %s\n", cfgPath)
		os.Exit(1)
	}

	// Auto-detect from settings.json.
	ccSettingsPath := filepath.Join(mustHomeDir(), ".claude", "settings.json")
	baseURL := "https://api.anthropic.com"
	apiKeyRef := "${ANTHROPIC_API_KEY}"
	if data, err := os.ReadFile(ccSettingsPath); err == nil {
		var doc struct {
			Env map[string]string `json:"env"`
		}
		if json.Unmarshal(data, &doc) == nil {
			if u := doc.Env["ANTHROPIC_BASE_URL"]; u != "" {
				baseURL = u
			}
			if k := doc.Env["ANTHROPIC_API_KEY"]; k != "" {
				apiKeyRef = k
			}
		}
	}

	cfg := config.DefaultConfig()
	cfg.ActiveBackend = "deepseek"

	// Set explicit strip_thinking defaults so the generated YAML is self-documenting.
	stripTrue := true
	bc := cfg.Backends["claude"]
	bc.BaseURL = baseURL
	bc.APIKey = apiKeyRef
	bc.StripThinking = &stripTrue
	cfg.Backends["claude"] = bc

	ds := cfg.Backends["deepseek"]
	ds.StripThinking = &stripTrue
	cfg.Backends["deepseek"] = ds

	if err := cfg.Save(); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to write config: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("Initialized %s\n", cfgPath)
	fmt.Printf("  base_url: %s\n", baseURL)
	fmt.Printf("  api_key:  %s\n", maskKey(apiKeyRef))
	fmt.Println("You can now edit the file to customize backend models and pricing.")
}

func mustHomeDir() string {
	home, _ := os.UserHomeDir()
	return home
}

// cmdStatusline reads Claude Code status JSON from stdin, replaces the model
// with the hi proxy's active backend model, then delegates to the original
// status line script for the rest (cost, cache, balance).
func cmdStatusline() {
	stdinData, _ := io.ReadAll(os.Stdin)

	// Query hi proxy for current backend model.
	cfg, _ := config.Load()
	proxyPort := cfg.ProxyPort
	model := ""
	activeBackend := ""
	resp, err := httpGetImpl(fmt.Sprintf("http://127.0.0.1:%d/_proxy/status", proxyPort))
	if err == nil {
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		var status struct {
			ActiveBackend string `json:"active_backend"`
		}
		if json.Unmarshal(body, &status) == nil {
			activeBackend = status.ActiveBackend
			// Read model name from config for the active backend.
			if bc, ok := cfg.Backends[status.ActiveBackend]; ok && bc.Models.Sonnet != "" {
				model = bc.Models.Sonnet
			}
		}
	}

	// Patch model and context_window in stdin JSON.
	if model != "" && len(stdinData) > 0 {
		var obj map[string]interface{}
		if json.Unmarshal(stdinData, &obj) == nil {
			if mod, ok := obj["model"].(map[string]interface{}); ok {
				mod["display_name"] = model
				mod["id"] = model
			}
			// Patch context window from backend config.
			if bc, ok := cfg.Backends[activeBackend]; ok {
				if cw, ok := obj["context_window"].(map[string]interface{}); ok {
					cw["context_window_size"] = float64(bc.ContextWindowOr())
				}
			}
			if patched, err := json.Marshal(obj); err == nil {
				stdinData = patched
			}
		}
	}
	// Delegate to the original status line script (auto-detected and saved
	// by CCOverride when it replaced statusLine.command with hi).
	realScript := config.OriginalStatusCommand()
	if realScript != "" {
		// Split command string into executable and arguments.
		var exe string
		var args []string
		if strings.Contains(realScript, " ") {
			parts := strings.Fields(realScript)
			exe = parts[0]
			args = parts[1:]
		} else {
			exe = realScript
		}
		// Look up in PATH if it's a bare name.
		if !strings.Contains(exe, "/") && !strings.Contains(exe, "\\") {
			if p, err := exec.LookPath(exe); err == nil {
				exe = p
			}
		}
		logx.Debug("statusline: delegating to %s %v", exe, args)

		cmd := exec.Command(exe, args...)
		cmd.Stdin = bytes.NewReader(stdinData)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			logx.Debug("statusline: delegate failed: %v", err)
		}
	}
}

func cmdProxy() {
	backend := parseBackend()
	cfg, err := config.Load()
	if err != nil {
		logx.Fatalf("Failed to load config: %v", err)
	}

	// Persist --backend flag to config so hi cc picks up the same default.
	if backend != "" && backend != cfg.ActiveBackend {
		cfg.ActiveBackend = backend
		if err := cfg.Save(); err != nil {
			logx.Warn("Failed to save active_backend: %v", err)
		}
	}

	applyListenFlags(cfg)

	logx.Info("hi %s — Claude Code multi-backend proxy", version)
	logx.Info("Config:   ~/.hi/config.yaml")
	logx.Info("Backends: claude, deepseek")
	logx.Info("Active:   %s", cfg.ActiveBackend)
	fmt.Println()

	// Generate slash commands so users can type /deepseek or /claude.
	if err := config.GenerateSlashCommands(cfg); err != nil {
		logx.Warn("failed to generate slash commands: %v", err)
	}

	defer logx.Close()
	if err := proxy.StartServer(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "hi: %v\n", err)
		os.Exit(1)
	}
}

func cmdLaunch() {
	backend := parseBackend()

	cfg, err := config.Load()
	if err != nil {
		logx.Fatalf("Failed to load config: %v", err)
	}

	if backend != "" && backend != cfg.ActiveBackend {
		cfg.ActiveBackend = backend
		if err := cfg.Save(); err != nil {
			logx.Warn("Warning: failed to save config: %v", err)
		}
	} else if backend == "" {
		backend = cfg.ActiveBackend
	}

	if _, ok := cfg.Backends[backend]; !ok {
		logx.Fatalf("Unknown backend: %s (available: claude, deepseek)", backend)
	}

	applyListenFlags(cfg)

	errCh, shutdown, err := proxy.StartServerInBackground(cfg)
	if err != nil {
		logx.Fatalf("Failed to start proxy: %v", err)
	}

	if proxyErr := <-errCh; proxyErr != nil {
		shutdown()
		fmt.Fprintf(os.Stderr, "hi: %v\n", proxyErr)
		return
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	defer func() {
		signal.Stop(sigCh)
		shutdown()
		logx.Close()
	}()

	cfgPath, _ := config.Path()
	fmt.Printf("\nhi: Claude Code starting with backend: %s\n", backend)
	fmt.Printf("hi: Config \u2192 %s\n", cfgPath)
	fmt.Printf("hi: Proxy  at http://%s:%d\n", proxyAdvertiseHost(), cfg.ProxyPort)
	fmt.Printf("hi: Switch backend: curl -sX POST http://%s:%d/_proxy/mode -d 'backend=<name>'\n", proxyAdvertiseHost(), cfg.ProxyPort)
	if lf := logx.FilePath(); lf != "" {
		fmt.Printf("hi: Logs → %s (level=%s)\n", lf, logLevel)
	}
	skipPerms := cfg.Yolo || dangerouslySkipPermissions(subcommandArgs(os.Args))
	if skipPerms {
		fmt.Println("hi: WARNING: launching Claude Code with --dangerously-skip-permissions")
		logx.Warn("Launching Claude Code with --dangerously-skip-permissions")
	}
	fmt.Println()

	// Generate slash commands so users can type /deepseek or /claude.
	if err := config.GenerateSlashCommands(cfg); err != nil {
		logx.Warn("failed to generate slash commands: %v", err)
	}

	claudeArgs := buildClaudeArgs(subcommandArgs(os.Args), nil, cfg.Yolo)
	claudeCmd := exec.Command("claude", claudeArgs...)
	claudeCmd.Stdin = os.Stdin
	claudeCmd.Stdout = os.Stdout
	claudeCmd.Stderr = os.Stderr

	apiKey := config.ResolveAPIKey(cfg.Backends[backend].APIKey)
	proxyURL := fmt.Sprintf("http://%s:%d", proxyAdvertiseHost(), cfg.ProxyPort)

	// Temporarily patch ~/.claude/settings.json so Claude Code reads
	// hi's env vars instead of the persisted ones. ANTHROPIC_API_KEY
	// is intentionally left untouched — Claude Code needs it locally.
	restoreCC, _ := config.CCOverride(map[string]string{
		"ANTHROPIC_BASE_URL":             proxyURL,
		"ANTHROPIC_AUTH_TOKEN":           apiKey,
		"ANTHROPIC_MODEL":                claudeTierModels.Sonnet,
		"ANTHROPIC_DEFAULT_OPUS_MODEL":   claudeTierModels.Opus,
		"ANTHROPIC_DEFAULT_SONNET_MODEL": claudeTierModels.Sonnet,
		"ANTHROPIC_DEFAULT_HAIKU_MODEL":     claudeTierModels.Haiku,
		"CLAUDE_CODE_AUTO_COMPACT_WINDOW":   fmt.Sprintf("%d", cfg.Env.AutoCompactWindow),
		"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE":   fmt.Sprintf("%d", cfg.Env.AutocompactPctOverride),
	}, !preserveStatusline())
	defer restoreCC()

	logx.Info("Launching Claude Code with environment:")
	logx.Info("  ANTHROPIC_BASE_URL             = %s", proxyURL)
	logx.Info("  ANTHROPIC_AUTH_TOKEN           = %s", maskKey(apiKey))
	logx.Info("  ANTHROPIC_MODEL                = %s", claudeTierModels.Sonnet)
	logx.Info("  ANTHROPIC_DEFAULT_OPUS_MODEL   = %s", claudeTierModels.Opus)
	logx.Info("  ANTHROPIC_DEFAULT_SONNET_MODEL = %s", claudeTierModels.Sonnet)
	logx.Info("  ANTHROPIC_DEFAULT_HAIKU_MODEL  = %s", claudeTierModels.Haiku)
	logx.Info("  HTTP_PROXY                     = %s", proxyURL)
	logx.Info("  HTTPS_PROXY                    = %s", proxyURL)
	logx.Info("  ANTHROPIC_API_KEY              = <kept from settings.json>")
	logx.Info("")

	env := os.Environ()
	// Strip inherited Anthropic vars FIRST, then append hi's own.
	env = filterEnv(env, "ANTHROPIC_BASE_URL")
	env = filterEnv(env, "ANTHROPIC_AUTH_TOKEN")
	env = filterEnv(env, "ANTHROPIC_MODEL")
	// Set HTTP_PROXY/HTTPS_PROXY so Claude Code's direct HTTPS connections
	// (telemetry, MCP registry to api.anthropic.com) are routed through
	// our proxy, where they are blocked. Without this, Claude Code
	// hardcodes api.anthropic.com URLs that bypass ANTHROPIC_BASE_URL.
	env = filterEnv(env, "HTTP_PROXY")
	env = filterEnv(env, "HTTPS_PROXY")
	env = filterEnv(env, "NO_PROXY")
	env = append(env,
		fmt.Sprintf("CLAUDE_CODE_AUTO_COMPACT_WINDOW=%d", cfg.Env.AutoCompactWindow),
		fmt.Sprintf("CLAUDE_AUTOCOMPACT_PCT_OVERRIDE=%d", cfg.Env.AutocompactPctOverride),
		fmt.Sprintf("CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=%d", boolToInt(cfg.Env.DisableNonessentialTraffic)),
		fmt.Sprintf("HTTP_PROXY=%s", proxyURL),
		fmt.Sprintf("HTTPS_PROXY=%s", proxyURL),
		fmt.Sprintf("ANTHROPIC_BASE_URL=%s", proxyURL),
		fmt.Sprintf("ANTHROPIC_AUTH_TOKEN=%s", apiKey),
		fmt.Sprintf("ANTHROPIC_MODEL=%s", claudeTierModels.Sonnet),
		fmt.Sprintf("ANTHROPIC_DEFAULT_OPUS_MODEL=%s", claudeTierModels.Opus),
		fmt.Sprintf("ANTHROPIC_DEFAULT_SONNET_MODEL=%s", claudeTierModels.Sonnet),
		fmt.Sprintf("ANTHROPIC_DEFAULT_HAIKU_MODEL=%s", claudeTierModels.Haiku),
	)
	claudeCmd.Env = env

	go func() {
		<-sigCh
		if claudeCmd.Process != nil {
			claudeCmd.Process.Signal(syscall.SIGINT)
		}
	}()

	if err := claudeCmd.Run(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			os.Exit(exitErr.ExitCode())
		}
		logx.Warn("Claude Code exited with error: %v", err)
	}

	fmt.Println("\nhi: Claude Code exited. Proxy stopped.")
}

// cmdAgent attaches a Claude Code agent to an already-running proxy.
func cmdAgent() {
	backend := parseBackend()
	cfg, err := config.Load()
	if err != nil {
		logx.Fatalf("Failed to load config: %v", err)
	}
	if backend == "" {
		backend = cfg.ActiveBackend
	}
	bc, ok := cfg.Backends[backend]
	if !ok {
		logx.Fatalf("Unknown backend: %s", backend)
	}

	// If --backend was specified explicitly, check proxy status and switch if needed.
	if parseBackend() != "" {
		if active, ok := proxyStatus(cfg.ProxyPort); ok {
			if active != backend {
				fmt.Printf("hi: switching proxy backend: %s → %s\n", active, backend)
				if err := proxySwitch(cfg.ProxyPort, backend); err != nil {
					logx.Warn("Failed to switch proxy backend: %v", err)
				} else {
					logx.Info("Switched proxy backend: %s → %s", active, backend)
				}
			} else {
				logx.Debug("Proxy already on backend %s, no switch needed", backend)
			}
		}
	}

	apiKey := config.ResolveAPIKey(bc.APIKey)
	proxyURL := fmt.Sprintf("http://%s:%d", proxyAdvertiseHost(), cfg.ProxyPort)

	fmt.Printf("\nhi: Claude Code agent starting (backend: %s, proxy: %s)\n", backend, proxyURL)
	fmt.Printf("hi: Hot-switch: curl -sX POST %s/_proxy/mode -d 'backend=<name>'\n", proxyURL)
	if cfg.Yolo || dangerouslySkipPermissions(subcommandArgs(os.Args)) {
		fmt.Println("hi: WARNING: launching Claude Code with --dangerously-skip-permissions")
		logx.Warn("Launching Claude Code with --dangerously-skip-permissions")
	}
	fmt.Println()

	// Patch settings.json temporarily so Claude Code reads the proxy address.
	// Settings.json env has higher priority than process env vars.
	restoreCC, _ := config.CCOverride(map[string]string{
		"ANTHROPIC_BASE_URL":             proxyURL,
		"ANTHROPIC_AUTH_TOKEN":           apiKey,
		"ANTHROPIC_MODEL":                claudeTierModels.Sonnet,
		"ANTHROPIC_DEFAULT_OPUS_MODEL":   claudeTierModels.Opus,
		"ANTHROPIC_DEFAULT_SONNET_MODEL": claudeTierModels.Sonnet,
		"ANTHROPIC_DEFAULT_HAIKU_MODEL":     claudeTierModels.Haiku,
		"CLAUDE_CODE_AUTO_COMPACT_WINDOW":   fmt.Sprintf("%d", cfg.Env.AutoCompactWindow),
		"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE":   fmt.Sprintf("%d", cfg.Env.AutocompactPctOverride),
	}, !preserveStatusline())
	defer restoreCC()

	// Generate slash commands so this agent has /deepseek /claude.
	config.GenerateSlashCommands(cfg)

	claudeArgs := buildClaudeArgs(subcommandArgs(os.Args), resumeArgs(), cfg.Yolo)
	claudeCmd := exec.Command("claude", claudeArgs...)
	claudeCmd.Stdin = os.Stdin
	claudeCmd.Stdout = os.Stdout
	claudeCmd.Stderr = os.Stderr

	env := os.Environ()
	env = filterEnv(env, "ANTHROPIC_BASE_URL")
	env = filterEnv(env, "ANTHROPIC_AUTH_TOKEN")
	env = filterEnv(env, "ANTHROPIC_MODEL")
	// Set HTTP_PROXY/HTTPS_PROXY to route all Claude Code traffic through proxy.
	env = filterEnv(env, "HTTP_PROXY")
	env = filterEnv(env, "HTTPS_PROXY")
	env = filterEnv(env, "NO_PROXY")
	env = append(env,
		fmt.Sprintf("CLAUDE_CODE_AUTO_COMPACT_WINDOW=%d", cfg.Env.AutoCompactWindow),
		fmt.Sprintf("CLAUDE_AUTOCOMPACT_PCT_OVERRIDE=%d", cfg.Env.AutocompactPctOverride),
		fmt.Sprintf("CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=%d", boolToInt(cfg.Env.DisableNonessentialTraffic)),
		fmt.Sprintf("HTTP_PROXY=%s", proxyURL),
		fmt.Sprintf("HTTPS_PROXY=%s", proxyURL),
		fmt.Sprintf("ANTHROPIC_BASE_URL=%s", proxyURL),
		fmt.Sprintf("ANTHROPIC_AUTH_TOKEN=%s", apiKey),
		fmt.Sprintf("ANTHROPIC_MODEL=%s", claudeTierModels.Sonnet),
		fmt.Sprintf("ANTHROPIC_DEFAULT_OPUS_MODEL=%s", claudeTierModels.Opus),
		fmt.Sprintf("ANTHROPIC_DEFAULT_SONNET_MODEL=%s", claudeTierModels.Sonnet),
		fmt.Sprintf("ANTHROPIC_DEFAULT_HAIKU_MODEL=%s", claudeTierModels.Haiku),
	)
	claudeCmd.Env = env

	// Forward signals to Claude Code.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		if claudeCmd.Process != nil {
			claudeCmd.Process.Signal(syscall.SIGINT)
		}
	}()
	defer signal.Stop(sigCh)

	if err := claudeCmd.Run(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			os.Exit(exitErr.ExitCode())
		}
		logx.Warn("Claude Code exited with error: %v", err)
	}
}

// proxyStatus queries the proxy's /_proxy/status endpoint and returns
// the current active backend. The second return value is false if the
// proxy is not reachable.
func proxyStatus(port int) (string, bool) {
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/_proxy/status", port))
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	var s struct {
		ActiveBackend string `json:"active_backend"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&s); err != nil {
		return "", false
	}
	return s.ActiveBackend, true
}

// proxySwitch sends POST /_proxy/mode to switch the active backend.
func proxySwitch(port int, backend string) error {
	body := fmt.Sprintf("backend=%s", backend)
	resp, err := http.Post(
		fmt.Sprintf("http://127.0.0.1:%d/_proxy/mode", port),
		"application/x-www-form-urlencoded",
		strings.NewReader(body),
	)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	return nil
}

func parseBackend() string {
	for i, arg := range os.Args {
		if (arg == "--backend" || arg == "-b") && i+1 < len(os.Args) {
			return os.Args[i+1]
		}
	}
	return ""
}

// projectSessions lists Claude Code session transcripts saved for dir
// (newest first). Layout: ~/.claude/projects/<path with every
// non-alphanumeric char replaced by '-'>/<uuid>.jsonl
func projectSessions(dir string) []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	escaped := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '-'
	}, dir)
	entries, err := filepath.Glob(filepath.Join(home, ".claude", "projects", escaped, "*.jsonl"))
	if err != nil || len(entries) == 0 {
		return nil
	}
	sort.Slice(entries, func(i, j int) bool {
		mi, mj := sessionMtime(entries[i]), sessionMtime(entries[j])
		if mi.Equal(mj) {
			return entries[i] > entries[j]
		}
		return mi.After(mj)
	})
	return entries
}

func sessionMtime(path string) time.Time {
	if fi, err := os.Stat(path); err == nil {
		return fi.ModTime()
	}
	return time.Time{}
}

// resumeArgs asks whether to attach to an existing session for the current
// directory. Returns claude args to resume (--resume opens the native
// picker, --continue attaches the most recent session directly).
func resumeArgs() []string {
	for _, a := range os.Args[2:] {
		if a == "--resume" || a == "-r" || a == "--continue" || a == "-c" {
			return nil // user already chose
		}
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil
	}
	sessions := projectSessions(cwd)
	if len(sessions) == 0 {
		return nil
	}
	fmt.Printf("hi: %d previous session(s) found for this project.\n", len(sessions))
	fmt.Print("Resume one? [r] resume picker / [c] continue most recent / [Enter] start fresh: ")
	reader := bufio.NewReader(os.Stdin)
	answer, _ := reader.ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "r", "resume":
		return []string{"--resume"}
	case "c", "continue":
		return []string{"--continue"}
	}
	return nil
}

func parseHost() string {
	for i, arg := range os.Args {
		if (arg == "--host" || arg == "-H") && i+1 < len(os.Args) {
			return os.Args[i+1]
		}
	}
	return ""
}

func parsePort() int {
	for i, arg := range os.Args {
		if (arg == "--port" || arg == "-p") && i+1 < len(os.Args) {
			p, err := strconv.Atoi(os.Args[i+1])
			if err != nil {
				logx.Fatalf("Invalid port: %s", os.Args[i+1])
			}
			return p
		}
	}
	return 0
}

// applyListenFlags overrides the proxy listen address from --host/--port for
// this run only. The values are not persisted to config.yaml, since clients
// keep connecting via the loopback address.
func applyListenFlags(cfg *config.Config) {
	if h := parseHost(); h != "" {
		cfg.ProxyHost = h
	}
	if p := parsePort(); p != 0 {
		if p < 1 || p > 65535 {
			logx.Fatalf("Port out of range: %d", p)
		}
		cfg.ProxyPort = p
	}
}

func parseProxyHost() string {
	for i, arg := range os.Args {
		if arg == "--proxy-host" && i+1 < len(os.Args) {
			return os.Args[i+1]
		}
	}
	return ""
}

// proxyAdvertiseHost returns the host advertised to Claude Code as
// ANTHROPIC_BASE_URL. Defaults to 127.0.0.1; override with --proxy-host to
// point clients (e.g. Claude Code on another machine) at a reachable address.
// This is independent of --host (the listen address): the proxy may bind
// 0.0.0.0 while advertising a specific routable IP.
func proxyAdvertiseHost() string {
	if h := parseProxyHost(); h != "" {
		return h
	}
	return "127.0.0.1"
}

func parseLogLevelFlag() string {
	for i, arg := range os.Args {
		if arg == "--log-level" && i+1 < len(os.Args) {
			return os.Args[i+1]
		}
	}
	return ""
}

func preserveStatusline() bool {
	for _, a := range os.Args {
		if a == "--preserve-statusline" {
			return true
		}
	}
	return false
}

func subcommandArgs(argv []string) []string {
	if len(argv) > 2 {
		return argv[2:]
	}
	return nil
}

func dangerouslySkipPermissions(args []string) bool {
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-b", "--backend", "-p", "--port", "-H", "--host", "--proxy-host", "--log-level", "--log-file":
			i++
		case "-y", "--yolo", "--dangerously-skip-permissions":
			return true
		}
	}
	return false
}

func buildClaudeArgs(args []string, resume []string, cfgYolo bool) []string {
	out := make([]string, 0, len(resume)+1)
	out = append(out, resume...)
	if cfgYolo || dangerouslySkipPermissions(args) {
		out = append(out, "--dangerously-skip-permissions")
	}
	return out
}

func parseLogFile() string {
	for i, arg := range os.Args {
		if arg == "--log-file" && i+1 < len(os.Args) {
			return os.Args[i+1]
		}
	}
	return ""
}

func waitForProxy(port int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	url := fmt.Sprintf("http://127.0.0.1:%d/_proxy/status", port)

	for time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		resp, err := httpGet(url)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return true
			}
		}
	}
	return false
}

func httpGet(url string) (*httpResponse, error) {
	return httpGetImpl(url)
}

func maskKey(s string) string {
	if len(s) <= 8 {
		return "<empty>"
	}
	return "***" + s[len(s)-4:]
}

func filterEnv(env []string, key string) []string {
	prefix := key + "="
	filtered := make([]string, 0, len(env))
	for _, e := range env {
		if len(e) >= len(prefix) && e[:len(prefix)] == prefix {
			continue
		}
		filtered = append(filtered, e)
	}
	return filtered
}

func boolToInt(b *bool) int {
	if b != nil && *b {
		return 1
	}
	return 0
}
