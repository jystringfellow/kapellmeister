package loop

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/charmbracelet/x/ansi"
)

var providerStopPatterns = regexp.MustCompile(`(?i)^(?:you(['’]ve| have) (hit|reached) your [^.]{0,40}limit|you(['’]re| are) out of usage credits|your org is out of usage|usage limit reached|(?:5-hour|weekly) limit reached|credit balance is too low|exceeded its copilot budget|individual quota reached|exceeded retry limit, last status: 429)`)
var providerStopDisplaySuffix = regexp.MustCompile(`(?i)^(?:[.]|[.][ \t]+upgrade to continue[.]?|[.][ \t]+your limit will reset at[ \t]+[0-9]{1,2}(?::[0-9]{2})?[ \t]*(?:am|pm)[.]?|[∙·•][ \t]+resets[ \t]+[[:alnum:][:space:]:.,/+()_-]{1,80})$`)
var providerAccessPrompt = regexp.MustCompile(`(?i)^(?:please run /login|please log out and sign in again|invalid api key|access denied|authentication required|authorization failed)`)
var providerAccessWording = regexp.MustCompile(`(?i)(?:^|[^[:alnum:]])(?:policy|permission|access|authentication|authorization|credentials|safety|denied|refused)(?:$|[^[:alnum:]])`)

func providerBannerContent(line string) string {
	return strings.TrimLeftFunc(line, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune("│┃⎿✗×╰╯●⏺", r)
	})
}

func providerBannerMatch(line, prompt string) string {
	content := providerBannerContent(line)
	if len([]rune(line)) > 160 || providerAccessWording.MatchString(content) {
		return ""
	}
	match := providerStopPatterns.FindString(content)
	if match != "" {
		suffix := strings.TrimSpace(content[len(match):])
		if suffix != "" && !providerStopDisplaySuffix.MatchString(suffix) {
			return ""
		}
	} else if structuredRateLimit(content) {
		match = "API Error: 429"
	}
	if match == "" || strings.Contains(strings.ToLower(prompt), strings.ToLower(match)) {
		return ""
	}
	return match
}

func structuredRateLimit(content string) bool {
	const prefix = "api error: 429 "
	if !strings.HasPrefix(strings.ToLower(content), prefix) {
		return false
	}
	var response struct {
		Type  string `json:"type"`
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(content[len(prefix):]), &response); err != nil {
		return false
	}
	return response.Type == "rate_limit_error" && response.Error.Type == "" ||
		(response.Type == "" || response.Type == "error") && response.Error.Type == "rate_limit_error"
}

func FindProviderStop(screen, prompt string) string {
	screen = ansi.Strip(screen)
	if FindPermissionDialog(screen) != "" {
		return ""
	}
	lines := strings.Split(screen, "\n")
	prompt = cleanText(ansi.Strip(prompt))
	count := 0
	for i := len(lines) - 1; i >= 0 && count < 8; i-- {
		line := cleanText(lines[i])
		if !strings.ContainsFunc(line, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
			continue
		}
		count++
		content := providerBannerContent(line)
		if providerAccessPrompt.MatchString(content) || permissionQuestionRE.MatchString(content) {
			return ""
		}
		if providerBannerMatch(line, prompt) != "" {
			return line
		}
		if i > 0 && count < 8 && content == line {
			previous := cleanText(lines[i-1])
			joined := previous + " " + line
			if match := providerBannerMatch(joined, prompt); previous != "" && len(match) > len(providerBannerContent(previous)) {
				return joined
			}
		}
	}
	return ""
}

func providerStopStatus(status string) bool {
	switch status {
	case "idle", "completed", "error":
		return true
	default:
		return false
	}
}

func (e *Engine) providerStopLine(ctx context.Context, id, prompt string) (string, error) {
	if e.Watcher == nil || id == "" {
		return "", nil
	}
	terminals, err := e.Watcher.Terminals(ctx)
	if err != nil {
		return "", fmt.Errorf("listing terminals: %w", err)
	}
	for _, terminal := range terminals {
		if terminal.ID != id {
			continue
		}
		if !providerStopStatus(terminal.Status) {
			return "", nil
		}
		screen, err := e.Watcher.Output(ctx, id)
		if err != nil {
			return "", fmt.Errorf("reading terminal output: %w", err)
		}
		return FindProviderStop(screen, prompt), nil
	}
	return "", nil
}
