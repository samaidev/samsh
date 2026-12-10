package main

import (
	"encoding/json"
	"fmt"
	"github.com/samaidev/samsh/samshcore"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// clientSpec describes one AI agent we know how to wire up.
type clientSpec struct {
	ID         string
	Name       string
	ConfigPath string // absolute path to the MCP config file
	Key        string // top-level key holding the server map ("mcpServers" mostly)
	Present    bool
}

// configHome returns the user config directory in a cross-platform way.
func configHome() string {
	if h, err := os.UserConfigDir(); err == nil {
		return h
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config")
}

func homeDir() string {
	h, _ := os.UserHomeDir()
	return h
}

// detectClients returns every known client with a Present flag.
func detectClients() []clientSpec {
	cfg := configHome()
	home := homeDir()
	// Claude Desktop uses different roots per OS.
	claudeDesktop := filepath.Join(cfg, "Claude", "claude_desktop_config.json")
	if samshcore.IsWindows() {
		claudeDesktop = filepath.Join(home, "AppData", "Roaming", "Claude", "claude_desktop_config.json")
	} else if runtimeIsDarwin() {
		claudeDesktop = filepath.Join(home, "Library", "Application Support", "Claude", "claude_desktop_config.json")
	}

	candidates := []clientSpec{
		{ID: "claude-code", Name: "Claude Code CLI", ConfigPath: filepath.Join(home, ".claude.json"), Key: "mcpServers"},
		{ID: "claude-desktop", Name: "Claude Desktop", ConfigPath: claudeDesktop, Key: "mcpServers"},
		{ID: "cursor", Name: "Cursor", ConfigPath: filepath.Join(home, ".cursor", "mcp.json"), Key: "mcpServers"},
		{ID: "windsurf", Name: "Windsurf", ConfigPath: filepath.Join(home, ".codeium", "windsurf", "mcp_config.json"), Key: "mcpServers"},
		{ID: "codex", Name: "Codex CLI", ConfigPath: filepath.Join(home, ".codex", "config.json"), Key: "mcpServers"},
		{ID: "copilot-cli", Name: "Copilot CLI", ConfigPath: filepath.Join(cfg, "github-copilot", "mcp.json"), Key: "mcpServers"},
		{ID: "zed", Name: "Zed", ConfigPath: filepath.Join(cfg, "zed", "settings.json"), Key: "context_servers"},
		{ID: "opencode", Name: "OpenCode", ConfigPath: filepath.Join(cfg, "opencode", "opencode.json"), Key: "mcp"},
		{ID: "devin", Name: "Devin", ConfigPath: filepath.Join(home, ".devin", "mcp.json"), Key: "mcpServers"},
		{ID: "antigravity", Name: "Antigravity", ConfigPath: filepath.Join(home, ".antigravity", "mcp.json"), Key: "mcpServers"},
		{ID: "grok", Name: "Grok CLI", ConfigPath: filepath.Join(home, ".grok", "mcp.json"), Key: "mcpServers"},
		{ID: "hermes", Name: "Hermes", ConfigPath: filepath.Join(home, ".hermes", "mcp.json"), Key: "mcpServers"},
		{ID: "qoder-cli", Name: "Qoder CLI", ConfigPath: filepath.Join(home, ".qoder", "mcp.json"), Key: "mcpServers"},
	}
	for i := range candidates {
		if _, err := os.Stat(candidates[i].ConfigPath); err == nil {
			candidates[i].Present = true
		}
	}
	return candidates
}

func runtimeIsDarwin() bool { return strings.Contains(strings.ToLower(fmt.Sprint(osName())), "darwin") }

func osName() string {
	if samshcore.IsWindows() {
		return "windows"
	}
	if _, err := os.Stat("/System/Library"); err == nil {
		return "darwin"
	}
	return "linux"
}

// selfPath returns the path other programs should invoke to start samsh.
func selfPath() string {
	exe, err := os.Executable()
	if err != nil {
		return "samsh"
	}
	if real, e := filepath.EvalSymlinks(exe); e == nil {
		exe = real
	}
	return exe
}

// cmdInstall wires samsh into every detected client.
func cmdInstall(args []string) int {
	dryRun, args := samshcore.HasFlag(args, "dry-run")
	onlyS, args := samshcore.SplitFlag(args, "only")

	only := map[string]bool{}
	for _, id := range strings.Split(onlyS, ",") {
		id = strings.TrimSpace(id)
		if id != "" {
			only[id] = true
		}
	}

	clients := detectClients()
	self := selfPath()
	wired, skipped, failed := 0, 0, 0

	fmt.Printf("samsh install%s\n", map[bool]string{true: " (dry run)", false: ""}[dryRun])
	fmt.Printf("binary: %s\n\n", self)

	for _, c := range clients {
		if len(only) > 0 && !only[c.ID] {
			continue
		}
		if !c.Present {
			skipped++
			continue
		}
		if dryRun {
			fmt.Printf("  would configure %s -> %s\n", c.ID, c.ConfigPath)
			wired++
			continue
		}
		if err := installInto(c, self); err != nil {
			fmt.Printf("  FAILED %s: %v\n", c.ID, err)
			failed++
			continue
		}
		fmt.Printf("  configured %s -> %s\n", c.ID, c.ConfigPath)
		wired++
	}

	fmt.Printf("\n%d configured, %d not present, %d failed\n", wired, skipped, failed)
	if dryRun {
		fmt.Println("dry run: nothing was written. Re-run without --dry-run to apply.")
	} else if wired > 0 {
		fmt.Println("Restart your agent (or reload MCP servers), then run: samsh doctor")
	}
	if failed > 0 {
		return 1
	}
	return 0
}

// installInto adds or updates the samsh entry, preserving every other key and
// writing a .bak backup first.
func installInto(c clientSpec, self string) error {
	if err := os.MkdirAll(filepath.Dir(c.ConfigPath), 0o755); err != nil {
		return err
	}
	existing, err := os.ReadFile(c.ConfigPath)
	if err != nil && !os.IsNotExist(err) {
		return err
	}

	root := map[string]any{}
	comments := extractJSONCComments(existing)
	if len(existing) > 0 {
		clean := stripJSONComments(existing)
		if len(strings.TrimSpace(string(clean))) > 0 {
			if err := json.Unmarshal(clean, &root); err != nil {
				return fmt.Errorf("existing config is not valid JSON (%v); refusing to overwrite. Back it up and retry", err)
			}
		}
		if backup := c.ConfigPath + ".samsh.bak"; true {
			if _, statErr := os.Stat(backup); os.IsNotExist(statErr) {
				os.WriteFile(backup, existing, 0o644)
			}
		}
	}

	servers, ok := root[c.Key].(map[string]any)
	if !ok {
		servers = map[string]any{}
	}
	servers["samsh"] = map[string]any{
		"command": self,
		"args":    []string{"mcp"},
		"env":     map[string]any{},
	}
	root[c.Key] = servers

	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	final := append(out, '\n')
	if comments != "" && strings.HasSuffix(c.ConfigPath, ".json") {
		// Re-attach the leading JSONC comment banner we stripped.
		final = append([]byte(comments), final...)
	}
	return os.WriteFile(c.ConfigPath, final, 0o644)
}

// cmdUninstall removes what install added.
func cmdUninstall(args []string) int {
	removed := 0
	for _, c := range detectClients() {
		if !c.Present {
			continue
		}
		existing, err := os.ReadFile(c.ConfigPath)
		if err != nil {
			continue
		}
		root := map[string]any{}
		if err := json.Unmarshal(stripJSONComments(existing), &root); err != nil {
			fmt.Printf("  skip %s: unparseable config\n", c.ID)
			continue
		}
		servers, ok := root[c.Key].(map[string]any)
		if !ok {
			continue
		}
		if _, ok := servers["samsh"]; !ok {
			continue
		}
		delete(servers, "samsh")
		out, _ := json.MarshalIndent(root, "", "  ")
		if err := os.WriteFile(c.ConfigPath, append(out, '\n'), 0o644); err != nil {
			fmt.Printf("  FAILED %s: %v\n", c.ID, err)
			continue
		}
		fmt.Printf("  removed samsh from %s\n", c.ConfigPath)
		removed++
	}
	fmt.Printf("\n%d config(s) updated. Backups (*.samsh.bak) were left in place.\n", removed)
	return 0
}

// stripJSONComments removes // and /* */ comments so JSONC files parse.
func stripJSONComments(b []byte) []byte {
	out := make([]byte, 0, len(b))
	inStr, esc := false, false
	for i := 0; i < len(b); i++ {
		c := b[i]
		if inStr {
			out = append(out, c)
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			out = append(out, c)
			continue
		}
		if c == '/' && i+1 < len(b) && b[i+1] == '/' {
			for i < len(b) && b[i] != '\n' {
				i++
			}
			out = append(out, '\n')
			continue
		}
		if c == '/' && i+1 < len(b) && b[i+1] == '*' {
			i += 2
			for i+1 < len(b) && !(b[i] == '*' && b[i+1] == '/') {
				i++
			}
			i++
			continue
		}
		out = append(out, c)
	}
	return out
}

// extractJSONCComments keeps leading comment lines so we can restore them.
func extractJSONCComments(b []byte) string {
	var sb strings.Builder
	for _, line := range strings.Split(string(b), "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "//") {
			sb.WriteString(line + "\n")
			continue
		}
		if t != "" {
			break
		}
	}
	return sb.String()
}

func sortedClientIDs(clients []clientSpec) []string {
	ids := make([]string, 0, len(clients))
	for _, c := range clients {
		if c.Present {
			ids = append(ids, c.ID)
		}
	}
	sort.Strings(ids)
	return ids
}
