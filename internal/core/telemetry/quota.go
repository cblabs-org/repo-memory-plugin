/*
 * repo-memory-plugin (c) 2026 cblabs-org
 *
 * https://github.com/cblabs-org/repo-memory-plugin
 *
 * SPDX-License-Identifier: Apache-2.0
 *
 * Module: internal/core/telemetry/quota.go
 * Description: Queries, caches, and parses model pool quota remaining fractions via
 *              an MCP-isolated Antigravity CLI (`agy --log-file ... -p "/usage" --output-format json`).
 *
 * Exported Types / Functions:
 * - DefaultQuotaCacheTTL:         Default TTL for cached successful quota responses.
 * - DefaultQuotaErrorCacheTTL:    Default TTL for cached non-cancellation quota errors.
 * - DefaultQuotaCommandTimeout:   Default print timeout for `agy -p "/usage"`.
 * - QuotaBucket:                  Represents an individual model or quota bucket.
 * - QuotaGroup:                   Represents a logical group of quota buckets.
 * - QuotaStatus:                  Represents the parsed quota state returned by agy.
 *   - GetBucket():                Returns a quota bucket by its identifier.
 *   - RemainingFraction():        Returns the remaining quota fraction for a bucket ID.
 * - QuotaCacheEntry:              On-disk and in-memory cached quota probe record.
 * - SetLookPathForTesting():      Overrides exec.LookPath in unit tests and returns a restore func.
 * - SetExecCommandForTesting():   Overrides exec.CommandContext in unit tests and returns a restore func.
 * - SetNowForTesting():           Overrides time.Now in unit tests and returns a restore func.
 * - ResetQuotaCacheForTesting():  Clears the in-memory quota cache for deterministic unit tests.
 * - PrepareIsolatedAgyHome():     Prepares an MCP-isolated HOME directory with empty mcp_config.json.
 * - IsolatedAgyEnv():             Builds an environment slice isolating agy HOME and internal markers.
 * - CheckQuota():                 Executes isolated `agy -p "/usage"` and parses the resulting QuotaStatus.
 * - CheckQuotaCached():           Queries quota with in-memory and on-disk TTL caching.
 * - ParseQuotaOutput():           Parses raw JSON output from `agy -p "/usage"` into a QuotaStatus.
 */

// Package telemetry provides quota inspection and IDE token usage metadata parsing.
package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/cblabs-org/repo-memory-plugin/internal/core/config"
)

const (
	// DefaultQuotaCacheTTL is the default TTL for cached successful quota checks across repos and ticks.
	DefaultQuotaCacheTTL = 10 * time.Minute
	// DefaultQuotaErrorCacheTTL is the default TTL for cached transient quota probe errors.
	DefaultQuotaErrorCacheTTL = 2 * time.Minute
	// DefaultQuotaCommandTimeout is the default print-mode timeout for `agy -p "/usage"`.
	DefaultQuotaCommandTimeout = 15 * time.Second
)

var (
	lookPath      = exec.LookPath       // Injectable binary path lookup function for testing.
	execCommand   = exec.CommandContext // Injectable subprocess constructor for testing.
	nowFunc       = time.Now            // Injectable clock function for testing.
	quotaCacheMu  sync.Mutex
	quotaMemCache = make(map[string]QuotaCacheEntry)
)

// SetLookPathForTesting allows tests to override lookPath and returns a restore function.
func SetLookPathForTesting(fn func(string) (string, error)) func() {
	prev := lookPath
	lookPath = fn
	return func() { lookPath = prev }
}

// SetExecCommandForTesting allows tests to override execCommand and returns a restore function.
func SetExecCommandForTesting(fn func(context.Context, string, ...string) *exec.Cmd) func() {
	prev := execCommand
	execCommand = fn
	return func() { execCommand = prev }
}

// SetNowForTesting allows tests to override nowFunc and returns a restore function.
func SetNowForTesting(fn func() time.Time) func() {
	prev := nowFunc
	nowFunc = fn
	return func() { nowFunc = prev }
}

// ResetQuotaCacheForTesting clears the in-memory quota cache.
func ResetQuotaCacheForTesting() {
	quotaCacheMu.Lock()
	defer quotaCacheMu.Unlock()
	quotaMemCache = make(map[string]QuotaCacheEntry)
}

// QuotaBucket represents an individual model or quota bucket.
type QuotaBucket struct {
	ID                string     `json:"id"`                    // Unique identifier of the quota bucket.
	Name              string     `json:"name"`                  // Human-readable display name of the bucket.
	Description       string     `json:"description,omitempty"` // Optional description of the bucket pool.
	RemainingFraction float64    `json:"remaining_fraction"`    // Remaining quota fraction in the range [0.0, 1.0].
	ResetTime         *time.Time `json:"reset_time,omitempty"`  // Optional UTC timestamp when the quota bucket resets.
}

// QuotaGroup represents a logical group of quota buckets (e.g., "All Models").
type QuotaGroup struct {
	Name        string        `json:"name"`                  // Display name of the quota group.
	Description string        `json:"description,omitempty"` // Optional summary of the group.
	Buckets     []QuotaBucket `json:"buckets"`               // Quota buckets belonging to this group.
}

// QuotaStatus represents the parsed quota state returned by agy.
type QuotaStatus struct {
	Status      string        `json:"status"`                // Top-level command status string (e.g. "SUCCESS").
	Description string        `json:"description,omitempty"` // Summary description from the usage command payload.
	Groups      []QuotaGroup  `json:"groups"`                // Grouped quota buckets returned by agy.
	Buckets     []QuotaBucket `json:"buckets,omitempty"`     // Flattened list of all quota buckets across groups.
}

// GetBucket returns a bucket by its identifier.
func (q *QuotaStatus) GetBucket(id string) (QuotaBucket, bool) {
	for _, b := range q.Buckets {
		if b.ID == id {
			return b, true
		}
	}
	return QuotaBucket{}, false
}

// RemainingFraction returns the remaining fraction for a bucket by ID.
func (q *QuotaStatus) RemainingFraction(id string) (float64, bool) {
	b, ok := q.GetBucket(id)
	if !ok {
		return 0, false
	}
	return b.RemainingFraction, true
}

// rawAgyResponse captures the JSON output from `agy -p "/usage" --output-format json`.
type rawAgyResponse struct {
	ConversationID string `json:"conversation_id"` // Ephemeral conversation ID reported by agy.
	Status         string `json:"status"`          // Execution status string ("SUCCESS" on success).
	Response       string `json:"response"`        // Raw text or error message from agy.
	Command        struct {
		Name string `json:"name"` // Executed slash command name ("/usage").
		Data struct {
			Description string `json:"description"` // Human-readable usage summary.
			Groups      []struct {
				Name        string `json:"name"`        // Quota group name.
				Description string `json:"description"` // Quota group description.
				Buckets     []struct {
					ID                string  `json:"id"`                 // Bucket identifier.
					Name              string  `json:"name"`               // Bucket display name.
					Description       string  `json:"description"`        // Bucket description.
					RemainingFraction float64 `json:"remaining_fraction"` // Remaining quota fraction in [0.0, 1.0].
					ResetTime         string  `json:"reset_time"`         // RFC3339 timestamp string when quota resets.
				} `json:"buckets"` // Raw bucket entries within the group.
			} `json:"groups"` // Raw quota groups returned by the command.
		} `json:"data"` // Structured command output data.
	} `json:"command"` // Nested slash-command payload.
}

// QuotaCacheEntry stores a timestamped quota status or error for memory/disk caching.
type QuotaCacheEntry struct {
	CheckedAt time.Time    `json:"checked_at"`       // UTC timestamp when the quota check completed.
	Status    *QuotaStatus `json:"status,omitempty"` // Parsed quota status on success.
	Error     string       `json:"error,omitempty"`  // Error string on non-cancellation failure.
}

// PrepareIsolatedAgyHome creates and returns <baseDir>/agy-home configured with an empty
// .gemini/config/mcp_config.json so background `agy` invocations do not boot global user MCP
// servers or plugins, while preserving OS keyring symlinks for silent authentication.
func PrepareIsolatedAgyHome(baseDir string) (string, error) {
	if strings.TrimSpace(baseDir) == "" {
		baseDir = config.DataDir()
	}
	if strings.TrimSpace(baseDir) == "" {
		return "", fmt.Errorf("cannot resolve base directory for isolated agy home")
	}

	agyHome := filepath.Join(baseDir, "agy-home")
	geminiCfgDir := filepath.Join(agyHome, ".gemini", "config")
	if err := os.MkdirAll(geminiCfgDir, 0o755); err != nil {
		return "", fmt.Errorf("creating isolated agy config dir: %w", err)
	}

	mcpCfgPath := filepath.Join(geminiCfgDir, "mcp_config.json")
	emptyMCP := []byte("{\"mcpServers\":{}}\n")
	if cur, err := os.ReadFile(mcpCfgPath); err != nil || !bytes.Equal(cur, emptyMCP) {
		if err := os.WriteFile(mcpCfgPath, emptyMCP, 0o644); err != nil {
			return "", fmt.Errorf("writing isolated mcp_config.json: %w", err)
		}
	}

	realHome, err := os.UserHomeDir()
	if err == nil && realHome != "" && filepath.Clean(realHome) != filepath.Clean(agyHome) {
		switch runtime.GOOS {
		case "darwin":
			src := filepath.Join(realHome, "Library", "Keychains")
			dst := filepath.Join(agyHome, "Library", "Keychains")
			ensureDirSymlink(src, dst)
		case "linux":
			src := filepath.Join(realHome, ".local", "share", "keyrings")
			dst := filepath.Join(agyHome, ".local", "share", "keyrings")
			ensureDirSymlink(src, dst)
		}
	}

	return agyHome, nil
}

// ensureDirSymlink creates dst as a symlink to src when src exists and dst does not yet point to src.
func ensureDirSymlink(src, dst string) {
	info, err := os.Stat(src)
	if err != nil || !info.IsDir() {
		return
	}
	if target, err := os.Readlink(dst); err == nil && filepath.Clean(target) == filepath.Clean(src) {
		return
	}
	if _, err := os.Lstat(dst); err == nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return
	}
	_ = os.Symlink(src, dst)
}

// IsolatedAgyEnv returns a copy of baseEnv with HOME (and USERPROFILE on Windows) pointed to
// isolatedHome, inherited ANTIGRAVITY_GEMINI_DIR / ANTIGRAVITY_CONFIG_REL_DIR stripped, and
// REPO_MEMORY_INTERNAL=1 set so hooks/MCP in child agy processes stay isolated.
func IsolatedAgyEnv(baseEnv []string, isolatedHome string) []string {
	isWin := runtime.GOOS == "windows"
	shouldDrop := func(key string) bool {
		if isWin {
			key = strings.ToUpper(key)
		}
		switch key {
		case "HOME", "ANTIGRAVITY_GEMINI_DIR", "ANTIGRAVITY_CONFIG_REL_DIR", "REPO_MEMORY_INTERNAL":
			return true
		case "USERPROFILE":
			return isWin
		default:
			return false
		}
	}

	env := make([]string, 0, len(baseEnv)+3)
	for _, entry := range baseEnv {
		k, _, ok := strings.Cut(entry, "=")
		if ok && shouldDrop(k) {
			continue
		}
		env = append(env, entry)
	}
	env = append(env, "HOME="+isolatedHome, "REPO_MEMORY_INTERNAL=1")
	if isWin {
		env = append(env, "USERPROFILE="+isolatedHome)
	}
	return env
}

// CheckQuota queries an MCP- and log-isolated `agy -p "/usage" --output-format json` (zero tokens)
// and returns the current quota state across model pools.
// If agy is not in PATH, it returns an error.
func CheckQuota(ctx context.Context) (*QuotaStatus, error) {
	return checkQuotaWithBaseDir(ctx, "")
}

// checkQuotaWithBaseDir queries isolated `agy -p "/usage" --output-format json` using baseDir for agy-home.
func checkQuotaWithBaseDir(ctx context.Context, baseDir string) (*QuotaStatus, error) {
	cliBin := strings.TrimSpace(os.Getenv("ANTIGRAVITY_CLI_BIN"))
	if cliBin == "" {
		cliBin = "agy"
	}
	agyPath, err := lookPath(cliBin)
	if err != nil {
		return nil, fmt.Errorf("%s not found in PATH: %w", cliBin, err)
	}

	cmd := execCommand(ctx, agyPath,
		"--log-file", os.DevNull,
		"--print-timeout", DefaultQuotaCommandTimeout.String(),
		"-p", "/usage",
		"--output-format", "json",
	)
	cmd.Stdin = strings.NewReader("")
	var isolatedHome string
	if ih, isoErr := PrepareIsolatedAgyHome(baseDir); isoErr == nil && ih != "" {
		isolatedHome = ih
		cmd.Dir = isolatedHome
		cmd.Env = IsolatedAgyEnv(os.Environ(), isolatedHome)
	}

	out, err := cmd.Output()
	if isolatedHome != "" && len(out) > 0 {
		var meta struct {
			ConversationID string `json:"conversation_id"`
		}
		if json.Unmarshal(out, &meta) == nil && meta.ConversationID != "" {
			RemoveAgyConversation(isolatedHome, meta.ConversationID)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("executing agy usage: %w", err)
	}

	return ParseQuotaOutput(out)
}

// CheckQuotaCached returns a cached QuotaStatus when fresh in memory or at <dataDir>/quota_cache.json,
// otherwise executes an isolated CheckQuota probe and updates both caches.
// Context cancellation/deadline errors are never cached.
func CheckQuotaCached(ctx context.Context, dataDir string, ttl time.Duration) (*QuotaStatus, error) {
	if ttl <= 0 {
		ttl = DefaultQuotaCacheTTL
	}
	errTTL := DefaultQuotaErrorCacheTTL
	if ttl < errTTL {
		errTTL = ttl
	}

	trimmedDir := strings.TrimSpace(dataDir)
	cacheKey := trimmedDir
	if cacheKey == "" {
		cacheKey = "__mem__"
	}
	now := nowFunc().UTC()

	// --- Step 1: Check in-memory cache ---
	quotaCacheMu.Lock()
	memEntry, hasMem := quotaMemCache[cacheKey]
	quotaCacheMu.Unlock()
	if hasMem && isQuotaCacheFresh(memEntry, now, ttl, errTTL) {
		return unpackQuotaCacheEntry(memEntry)
	}

	// --- Step 2: Check on-disk cache (<dataDir>/quota_cache.json) ---
	if trimmedDir != "" {
		if diskEntry, ok := loadQuotaCacheFile(trimmedDir); ok && isQuotaCacheFresh(diskEntry, now, ttl, errTTL) {
			quotaCacheMu.Lock()
			quotaMemCache[cacheKey] = diskEntry
			quotaCacheMu.Unlock()
			return unpackQuotaCacheEntry(diskEntry)
		}
	}

	// --- Step 3: Probe live quota using isolated agy ---
	qs, err := checkQuotaWithBaseDir(ctx, trimmedDir)
	if err != nil && ctx != nil && ctx.Err() != nil {
		return nil, err
	}

	entry := QuotaCacheEntry{
		CheckedAt: nowFunc().UTC(),
	}
	if err != nil {
		entry.Error = err.Error()
	} else {
		entry.Status = qs
	}

	quotaCacheMu.Lock()
	quotaMemCache[cacheKey] = entry
	quotaCacheMu.Unlock()

	if trimmedDir != "" {
		_ = saveQuotaCacheFile(trimmedDir, entry)
	}

	return qs, err
}

func isQuotaCacheFresh(entry QuotaCacheEntry, now time.Time, ttl, errTTL time.Duration) bool {
	if entry.CheckedAt.IsZero() {
		return false
	}
	age := now.Sub(entry.CheckedAt)
	if age < 0 {
		return false
	}
	limit := ttl
	if entry.Error != "" {
		limit = errTTL
	}
	return age < limit
}

func unpackQuotaCacheEntry(entry QuotaCacheEntry) (*QuotaStatus, error) {
	if entry.Error != "" {
		return nil, fmt.Errorf("%s", entry.Error)
	}
	return entry.Status, nil
}

func loadQuotaCacheFile(dataDir string) (QuotaCacheEntry, bool) {
	path := filepath.Join(dataDir, "quota_cache.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return QuotaCacheEntry{}, false
	}
	var entry QuotaCacheEntry
	if err := json.Unmarshal(data, &entry); err != nil {
		return QuotaCacheEntry{}, false
	}
	return entry, true
}

func saveQuotaCacheFile(dataDir string, entry QuotaCacheEntry) error {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(entry, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(dataDir, "quota_cache.json")
	tmp := fmt.Sprintf("%s.%d.tmp", path, time.Now().UnixNano())
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// ParseQuotaOutput parses the raw JSON output from agy usage into a QuotaStatus.
func ParseQuotaOutput(data []byte) (*QuotaStatus, error) {
	// --- Step 1: Unmarshal raw JSON response and verify command status ---
	var raw rawAgyResponse
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("decoding agy usage response: %w", err)
	}

	if raw.Status != "" && raw.Status != "SUCCESS" {
		return nil, fmt.Errorf("agy returned non-success status %q: %s", raw.Status, raw.Response)
	}

	// --- Step 2: Convert raw groups and buckets into QuotaStatus ---
	qs := &QuotaStatus{
		Status:      raw.Status,
		Description: raw.Command.Data.Description,
		Groups:      make([]QuotaGroup, 0, len(raw.Command.Data.Groups)),
		Buckets:     make([]QuotaBucket, 0),
	}

	for _, g := range raw.Command.Data.Groups {
		group := QuotaGroup{
			Name:        g.Name,
			Description: g.Description,
			Buckets:     make([]QuotaBucket, 0, len(g.Buckets)),
		}

		for _, b := range g.Buckets {
			bucket := QuotaBucket{
				ID:                b.ID,
				Name:              b.Name,
				Description:       b.Description,
				RemainingFraction: b.RemainingFraction,
			}

			if b.ResetTime != "" {
				if t, err := time.Parse(time.RFC3339, b.ResetTime); err == nil {
					bucket.ResetTime = &t
				} else if t, err := time.Parse(time.RFC3339Nano, b.ResetTime); err == nil {
					bucket.ResetTime = &t
				}
			}

			group.Buckets = append(group.Buckets, bucket)
			qs.Buckets = append(qs.Buckets, bucket)
		}

		qs.Groups = append(qs.Groups, group)
	}

	return qs, nil
}
