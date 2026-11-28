package loop

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
)

type Tokens struct {
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens"`
	CacheReadTokens  int64 `json:"cache_read_tokens"`
}

func (t Tokens) add(other Tokens) Tokens {
	return Tokens{t.InputTokens + other.InputTokens, t.OutputTokens + other.OutputTokens, t.CacheWriteTokens + other.CacheWriteTokens, t.CacheReadTokens + other.CacheReadTokens}
}

func (t Tokens) subtract(other Tokens) Tokens {
	return Tokens{t.InputTokens - other.InputTokens, t.OutputTokens - other.OutputTokens, t.CacheWriteTokens - other.CacheWriteTokens, t.CacheReadTokens - other.CacheReadTokens}
}

func (t Tokens) valid() bool {
	return t.InputTokens >= 0 && t.OutputTokens >= 0 && t.CacheWriteTokens >= 0 && t.CacheReadTokens >= 0
}

type Usage struct {
	Known bool `json:"known"`
	*Tokens
	Models       map[string]Tokens `json:"models,omitempty"`
	Reason       string            `json:"reason,omitempty"`
	UnknownSteps int               `json:"unknown_steps,omitempty"`
}

func unknownUsage(reason string) Usage { return Usage{Reason: reason} }

const unknownModel = "unknown"

func modelOr(model, fallback string) string {
	if model != "" {
		return model
	}
	return fallback
}

func (u *Usage) addModel(model string, tokens Tokens) {
	if model == "" {
		model = unknownModel
	}
	if u.Tokens == nil {
		u.Tokens = &Tokens{}
		u.Models = make(map[string]Tokens)
	}
	u.Known = true
	*u.Tokens = u.Tokens.add(tokens)
	u.Models[model] = u.Models[model].add(tokens)
}

func (u *Usage) add(step Usage) {
	if !step.Known {
		u.UnknownSteps++
		return
	}
	for model, tokens := range step.Models {
		u.addModel(model, tokens)
	}
}

type UsageMeter interface {
	Open(context.Context, Step) (func() Usage, error)
}

type LogMeter struct {
	CopilotHome     string
	AntigravityHome string
	ClaudeHome      string
	CodexHome       string
	mu              sync.Mutex
	cwd             map[string]string
	windows         map[string]chan struct{}
	counted         map[string]map[string]struct{}
}

func claudeHome() string {
	if home := os.Getenv("CLAUDE_CONFIG_DIR"); home != "" {
		return home
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude")
}

func NewLogMeter() *LogMeter {
	home, _ := os.UserHomeDir()
	claude := claudeHome()
	codex := os.Getenv("CODEX_HOME")
	if codex == "" {
		codex = filepath.Join(home, ".codex")
	}
	copilot := os.Getenv("COPILOT_HOME")
	if copilot == "" {
		copilot = filepath.Join(home, ".copilot")
	}
	return &LogMeter{ClaudeHome: claude, CodexHome: codex, CopilotHome: copilot, AntigravityHome: filepath.Join(home, ".gemini", "antigravity-cli")}
}

const maxUsageRange = 64 << 20
const maxUsageLine = 4 << 20

func claudeProjectName(path string) string {
	units := utf16.Encode([]rune(path))
	var name strings.Builder
	var hash int32
	for _, unit := range units {
		hash = hash*31 + int32(unit)
		if unit >= 'a' && unit <= 'z' || unit >= 'A' && unit <= 'Z' || unit >= '0' && unit <= '9' {
			name.WriteByte(byte(unit))
		} else {
			name.WriteByte('-')
		}
	}
	result := name.String()
	if len(result) > 200 {
		h := int64(hash)
		if h < 0 {
			h = -h
		}
		result = result[:200] + "-" + strconv.FormatInt(h, 36)
	}
	return result
}

func (m *LogMeter) Open(ctx context.Context, step Step) (close func() Usage, err error) {
	close = func() Usage { return unknownUsage("unreadable-log") }
	var release func()
	handedOff := false
	defer func() {
		if recover() != nil {
			close = func() Usage { return unknownUsage("unreadable-log") }
			err = nil
		}
		if !handedOff && release != nil {
			release()
		}
	}()
	if step.Chair.Provider != "claude_code" && step.Chair.Provider != "codex" && step.Chair.Provider != "copilot_cli" && step.Chair.Provider != "antigravity_cli" {
		return func() Usage { return unknownUsage("unsupported-provider") }, nil
	}
	release, err = m.chairWindow(ctx, step)
	if err != nil {
		return nil, err
	}
	before, logErr := m.logs(step)
	if logErr != nil {
		return close, nil
	}
	handedOff = true
	return func() (usage Usage) {
		if release != nil {
			defer release()
		}
		usage = unknownUsage("unreadable-log")
		defer func() {
			if recover() != nil {
				usage = unknownUsage("unreadable-log")
			}
		}()
		after, err := m.logs(step)
		if err != nil {
			return usage
		}
		for path := range before {
			if _, ok := after[path]; !ok {
				return usage
			}
		}
		var grown []usageGrowth
		for path, log := range after {
			start := before[path].size
			size := log.size
			if size < start {
				return usage
			}
			if size == start {
				continue
			}
			data, err := readUsageRange(path, start, size)
			if err != nil {
				return usage
			}
			grown = append(grown, usageGrowth{path: path, parent: log.parent, start: start, data: data})
		}
		if len(grown) == 0 {
			return unknownUsage("no-log")
		}
		chosen := grown[0]
		matches := 0
		match := step.UsageMatch
		if match == "" {
			match = step.ReplyPath
		}
		for _, g := range grown {
			if g.path == g.parent && match != "" && bytes.Contains(g.data, []byte(match)) {
				chosen = g
				matches++
			}
		}
		if matches != 1 {
			return unknownUsage("ambiguous-log")
		}
		switch step.Chair.Provider {
		case "claude_code":
			return m.claudeWindow(grown, chosen.path, step.Chair.Model)
		case "copilot_cli":
			return copilotUsage(chosen.data, step.Chair.Model)
		case "antigravity_cli":
			return antigravityUsage(chosen.data, step.Chair.Model)
		}
		head, err := readUsageHead(chosen.path, chosen.start)
		if err != nil {
			return usage
		}
		return codexUsage(chosen.data, head, step.Chair.Model)
	}, nil
}

func (m *LogMeter) chairWindow(ctx context.Context, step Step) (func(), error) {
	if step.Concurrent {
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := "chair:" + step.Chair.Address
	if step.Chair.Address == "" {
		if step.ReuseTerminal == "" {
			return nil, nil
		}
		key = "terminal:" + step.ReuseTerminal
	}
	key = step.Dir + "\x00" + key
	m.mu.Lock()
	if m.windows == nil {
		m.windows = make(map[string]chan struct{})
	}
	slot := m.windows[key]
	if slot == nil {
		slot = make(chan struct{}, 1)
		m.windows[key] = slot
	}
	m.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case slot <- struct{}{}:
	}
	if err := ctx.Err(); err != nil {
		<-slot
		return nil, err
	}
	var once sync.Once
	return func() { once.Do(func() { <-slot }) }, nil
}

func readUsageRange(path string, start, end int64) ([]byte, error) {
	if end-start > maxUsageRange {
		return nil, errors.New("usage range exceeds limit")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data := make([]byte, end-start)
	if _, err = io.ReadFull(io.NewSectionReader(f, start, end-start), data); err != nil {
		return nil, err
	}
	if start > 0 {
		var previous [1]byte
		if _, err = f.ReadAt(previous[:], start-1); err != nil {
			return nil, err
		}
		if previous[0] != '\n' {
			i := bytes.IndexByte(data, '\n')
			if i < 0 {
				return nil, nil
			}
			data = data[i+1:]
		}
	}
	if i := bytes.LastIndexByte(data, '\n'); i >= 0 {
		return data[:i+1], nil
	}
	return nil, nil
}

func readUsageHead(path string, end int64) ([]byte, error) {
	if end > 64<<10 {
		end = 64 << 10
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data := make([]byte, end)
	_, err = io.ReadFull(f, data)
	if err != nil {
		return nil, err
	}
	if i := bytes.LastIndexByte(data, '\n'); i >= 0 {
		return data[:i+1], nil
	}
	return nil, nil
}

type usageSnapshot struct {
	size   int64
	parent string
}

type usageGrowth struct {
	path, parent string
	start        int64
	data         []byte
}

func (m *LogMeter) logs(step Step) (map[string]usageSnapshot, error) {
	paths := make(map[string]usageSnapshot)
	var dirs []string
	pattern := "*.jsonl"
	switch step.Chair.Provider {
	case "claude_code":
		dirs = []string{filepath.Join(m.ClaudeHome, "projects", claudeProjectName(step.Dir))}
	case "copilot_cli", "antigravity_cli":
		var err error
		if step.Chair.Provider == "copilot_cli" {
			dirs, err = usageSessionDirs(filepath.Join(m.CopilotHome, "session-state"))
			pattern = "events.jsonl"
		} else {
			dirs, err = usageSessionDirs(filepath.Join(m.AntigravityHome, "brain"), ".system_generated", "logs")
			pattern = "transcript.jsonl"
		}
		if err != nil {
			return nil, err
		}
	case "codex":
		now := time.Now()
		dirs = []string{filepath.Join(m.CodexHome, "sessions", now.Format("2006/01/02")), filepath.Join(m.CodexHome, "sessions", now.AddDate(0, 0, -1).Format("2006/01/02"))}
		pattern = "rollout-*.jsonl"
	}
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			match, _ := filepath.Match(pattern, entry.Name())
			if !match {
				continue
			}
			path := filepath.Join(dir, entry.Name())
			if entry.Type()&os.ModeSymlink != 0 {
				return nil, errors.New("usage log is a symlink")
			}
			info, err := os.Stat(path)
			if err != nil {
				return nil, err
			}
			if !info.Mode().IsRegular() {
				return nil, errors.New("usage log is not a regular file")
			}
			if step.Chair.Provider == "codex" || step.Chair.Provider == "copilot_cli" {
				cwd, err := m.sessionCwd(path, step.Chair.Provider)
				if err != nil {
					return nil, err
				}
				if cwd == "" || filepath.Clean(cwd) != filepath.Clean(step.Dir) {
					continue
				}
			}
			paths[path] = usageSnapshot{size: info.Size(), parent: path}
			if step.Chair.Provider == "claude_code" {
				if err := claudeSubagentLogs(path, paths); err != nil {
					return nil, err
				}
			}
		}
	}
	return paths, nil
}

func usageSessionDirs(root string, tail ...string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 {
			return nil, errors.New("usage session is a symlink")
		}
		if !entry.IsDir() {
			continue
		}
		path := filepath.Join(root, entry.Name())
		missing := false
		for _, name := range tail {
			path = filepath.Join(path, name)
			info, err := os.Lstat(path)
			if os.IsNotExist(err) {
				missing = true
				break
			}
			if err != nil {
				return nil, err
			}
			if !info.IsDir() {
				return nil, errors.New("usage path is not a directory")
			}
		}
		if !missing {
			dirs = append(dirs, path)
		}
	}
	return dirs, nil
}

func claudeSubagentLogs(parent string, paths map[string]usageSnapshot) error {
	session := strings.TrimSuffix(parent, ".jsonl")
	info, err := os.Lstat(session)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("usage session is not a directory")
	}
	dir := filepath.Join(session, "subagents")
	return filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if path == dir && os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return errors.New("usage subagent path is a symlink")
		}
		if entry.IsDir() {
			return nil
		}
		if path == dir {
			return errors.New("usage subagents is not a directory")
		}
		match, _ := filepath.Match("agent-*.jsonl", entry.Name())
		if !match {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return errors.New("usage subagent log is not a regular file")
		}
		paths[path] = usageSnapshot{size: info.Size(), parent: parent}
		return nil
	})
}

func (m *LogMeter) sessionCwd(path, provider string) (string, error) {
	m.mu.Lock()
	cwd, ok := m.cwd[path]
	m.mu.Unlock()
	if ok {
		return cwd, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(nil, maxUsageLine)
	if !scanner.Scan() {
		return "", scanner.Err()
	}
	var entry struct {
		Type    string `json:"type"`
		Payload struct {
			Cwd string `json:"cwd"`
		} `json:"payload"`
		Data struct {
			Context struct {
				Cwd string `json:"cwd"`
			} `json:"context"`
		} `json:"data"`
	}
	if json.Unmarshal(scanner.Bytes(), &entry) != nil {
		return "", nil
	}
	if provider == "copilot_cli" {
		if entry.Type != "session.start" {
			return "", nil
		}
		cwd = entry.Data.Context.Cwd
	} else {
		if entry.Type != "session_meta" {
			return "", nil
		}
		cwd = entry.Payload.Cwd
	}
	if cwd != "" {
		m.mu.Lock()
		if m.cwd == nil {
			m.cwd = make(map[string]string)
		}
		m.cwd[path] = cwd
		m.mu.Unlock()
	}
	return cwd, nil
}

func usageLines(data []byte, read func([]byte) bool) bool {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(nil, maxUsageLine)
	for scanner.Scan() {
		if len(strings.TrimSpace(string(scanner.Bytes()))) == 0 {
			continue
		}
		if !read(scanner.Bytes()) {
			return false
		}
	}
	return scanner.Err() == nil
}
