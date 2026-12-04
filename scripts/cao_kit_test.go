package scripts

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if mode := os.Getenv("FAKE_CAO_MODE"); mode != "" {
		os.Exit(runFakeCAOServer(mode))
	}
	os.Exit(m.Run())
}

func runFakeCAOServer(mode string) int {
	if pidFile := os.Getenv("FAKE_CAO_PID_FILE"); pidFile != "" {
		_ = os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600)
	}
	if mode == "crash" {
		fmt.Fprintln(os.Stderr, "ModuleNotFoundError: simulated broken dependency")
		return 1
	}
	host := os.Getenv("CAO_API_HOST")
	port := os.Getenv("CAO_API_PORT")
	if host == "" || port == "" {
		fmt.Fprintln(os.Stderr, "CAO_API_HOST and CAO_API_PORT are required")
		return 2
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(host, port))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		if mode == "500" {
			fmt.Fprintln(os.Stderr, "TypeError: get_logger() got an unexpected keyword argument")
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	server := &http.Server{Handler: mux}
	go func() { _ = server.Serve(listener) }()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	<-sig
	_ = server.Close()
	return 0
}

var kapellmeisterKits = []string{
	"../book/kits/kapellmeister/kapellmeister.yaml",
	"../.scoring-stage/kits/kapellmeister/kapellmeister.yaml",
}

func extractCAODefault(t *testing.T, raw string) string {
	t.Helper()
	match := regexp.MustCompile(`(?m)^  cao:\n    default: "([^"]+)"`).FindStringSubmatch(raw)
	if len(match) != 2 {
		t.Fatalf("could not find args.cao default in kit")
	}
	return match[1]
}

func extractCAOInstallScript(t *testing.T, raw string) string {
	t.Helper()
	lines := strings.Split(raw, "\n")
	for i, line := range lines {
		if !strings.Contains(line, "python3 -m venv") {
			continue
		}
		start := i
		for start > 0 && !strings.HasSuffix(strings.TrimSpace(lines[start]), "command: |") {
			start--
		}
		if !strings.HasSuffix(strings.TrimSpace(lines[start]), "command: |") {
			t.Fatalf("could not locate command: | header above python3 -m venv")
		}
		indent := len(lines[start+1]) - len(strings.TrimLeft(lines[start+1], " "))
		prefix := strings.Repeat(" ", indent)
		var out []string
		for j := start + 1; j < len(lines); j++ {
			if lines[j] == "" {
				out = append(out, "")
				continue
			}
			if !strings.HasPrefix(lines[j], prefix) {
				break
			}
			out = append(out, strings.TrimPrefix(lines[j], prefix))
		}
		return strings.Join(out, "\n")
	}
	t.Fatalf("could not find CAO install command in kit")
	return ""
}

func extractConstraintsHeredoc(t *testing.T, script string) string {
	t.Helper()
	re := regexp.MustCompile(`(?s)cat <<'EOF' >[^\n]+\n(.*?)\nEOF`)
	match := re.FindStringSubmatch(script)
	if len(match) != 2 {
		t.Fatalf("CAO install script lacks an inline constraints heredoc:\n%s", script)
	}
	return match[1]
}

func TestKapellmeisterKitsPinCAODependenciesAndConstrainOpenTelemetry(t *testing.T) {
	var firstConstraints string
	pinLine := regexp.MustCompile(`^[A-Za-z0-9._-]+==[^\s;]+(\s*;.+)?$`)
	otelPin := regexp.MustCompile(`^opentelemetry-api==([0-9]+)\.([0-9]+)\.`)

	for _, path := range kapellmeisterKits {
		t.Run(path, func(t *testing.T) {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			raw := string(data)
			caoVersion := extractCAODefault(t, raw)
			script := extractCAOInstallScript(t, raw)

			if !strings.Contains(script, `"opentelemetry-api<1.46"`) {
				t.Errorf("CAO install step must pass \"opentelemetry-api<1.46\" to pip install:\n%s", script)
			}
			if !strings.Contains(script, "-c ") {
				t.Errorf("CAO install step must pass a -c constraints file to pip install:\n%s", script)
			}

			constraints := extractConstraintsHeredoc(t, script)
			if firstConstraints == "" {
				firstConstraints = constraints
			} else if constraints != firstConstraints {
				t.Errorf("constraints block in %s differs from %s", path, kapellmeisterKits[0])
			}

			var sawCAO, sawOtel bool
			count := 0
			for _, line := range strings.Split(constraints, "\n") {
				line = strings.TrimSpace(line)
				if line == "" || strings.HasPrefix(line, "#") {
					continue
				}
				count++
				if !pinLine.MatchString(line) {
					t.Errorf("constraint line is not an exact == pin: %q", line)
				}
				if line == "cli-agent-orchestrator=="+caoVersion {
					sawCAO = true
				}
				if m := otelPin.FindStringSubmatch(line); len(m) == 3 {
					sawOtel = true
					major, _ := strconv.Atoi(m[1])
					minor, _ := strconv.Atoi(m[2])
					if major > 1 || (major == 1 && minor >= 46) {
						t.Errorf("opentelemetry-api pin %q must stay below 1.46", line)
					}
				}
			}
			if count < 20 {
				t.Errorf("expected full transitive CAO dependency pin set, found only %d entries", count)
			}
			if !sawCAO {
				t.Errorf("constraints block missing cli-agent-orchestrator==%s", caoVersion)
			}
			if !sawOtel {
				t.Errorf("constraints block missing opentelemetry-api pin")
			}
		})
	}
}

func runKitCAOInstall(t *testing.T, kitPath, fakeMode string) (output string, pipArgs string, pid int, home string, err error) {
	t.Helper()
	data, readErr := os.ReadFile(kitPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	raw := string(data)
	caoVersion := extractCAODefault(t, raw)
	script := strings.ReplaceAll(extractCAOInstallScript(t, raw), "${{ kit.args.cao }}", caoVersion)

	exe, exeErr := os.Executable()
	if exeErr != nil {
		t.Fatal(exeErr)
	}
	root := t.TempDir()
	home = filepath.Join(root, "home")
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pipLog := filepath.Join(root, "pip.args")
	pidFile := filepath.Join(root, "cao.pid")

	fakePython3 := fmt.Sprintf(`#!/bin/sh
set -eu
if [ "${1:-}" = "-m" ] && [ "${2:-}" = "venv" ]; then
  venv="$3"
  mkdir -p "$venv/bin"
  cat > "$venv/bin/pip" <<'PIPEOF'
#!/bin/sh
set -eu
printf '%%s\n' "$@" > %q
prev=""
for arg in "$@"; do
  if [ "$prev" = "-c" ]; then
    [ -s "$arg" ] || { echo "empty constraints file: $arg" >&2; exit 1; }
  fi
  prev="$arg"
done
PIPEOF
  cat > "$venv/bin/python" <<'PYEOF'
#!/bin/sh
exec %q "$@"
PYEOF
  cat > "$venv/bin/cao" <<'CAOEOF'
#!/bin/sh
exit 0
CAOEOF
  cat > "$venv/bin/cao-server" <<'SRVEOF'
#!/bin/sh
exec %q
SRVEOF
  chmod +x "$venv/bin/pip" "$venv/bin/python" "$venv/bin/cao" "$venv/bin/cao-server"
  exit 0
fi
exec %q "$@"
`, pipLog, mustFindPython3(t), exe, mustFindPython3(t))

	if err := os.WriteFile(filepath.Join(binDir, "python3"), []byte(fakePython3), 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("sh", "-c", script)
	cmd.Env = []string{
		"HOME=" + home,
		"PATH=" + binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"FAKE_CAO_MODE=" + fakeMode,
		"FAKE_CAO_PID_FILE=" + pidFile,
	}
	outBytes, runErr := cmd.CombinedOutput()
	if rawArgs, err := os.ReadFile(pipLog); err == nil {
		pipArgs = string(rawArgs)
	}
	if rawPID, err := os.ReadFile(pidFile); err == nil {
		pid, _ = strconv.Atoi(strings.TrimSpace(string(rawPID)))
	}
	return string(outBytes), pipArgs, pid, home, runErr
}

func mustFindPython3(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("python3")
	if err != nil {
		t.Fatalf("python3 is required for kit health check tests: %v", err)
	}
	return path
}

func waitForProcessGone(pid int, timeout time.Duration) bool {
	if pid <= 0 {
		return true
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err != nil {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return syscall.Kill(pid, 0) != nil
}

func TestKapellmeisterKitCAOInstallChecksHealthAndCleansUpServer(t *testing.T) {
	for _, kitPath := range kapellmeisterKits {
		t.Run(kitPath, func(t *testing.T) {
			t.Run("succeeds on HTTP 200 and cleans up temporary server", func(t *testing.T) {
				out, pipArgs, pid, home, err := runKitCAOInstall(t, kitPath, "200")
				if err != nil {
					t.Fatalf("install failed on healthy cao-server: %v\n%s", err, out)
				}
				if pid == 0 {
					t.Fatalf("expected install step to start cao-server for /health check\noutput:\n%s", out)
				}
				if !waitForProcessGone(pid, 2*time.Second) {
					t.Errorf("temporary cao-server pid %d still alive after install", pid)
				}
				for _, want := range []string{"-c\n", "cli-agent-orchestrator==2.5.4\n", "opentelemetry-api<1.46\n"} {
					if !strings.Contains(pipArgs, want) {
						t.Errorf("pip args missing %q:\n%s", want, pipArgs)
					}
				}
				if _, statErr := os.Stat(filepath.Join(home, ".aws", "cli-agent-orchestrator")); !os.IsNotExist(statErr) {
					t.Errorf("health check polluted default CAO home under $HOME/.aws/cli-agent-orchestrator")
				}
			})

			t.Run("fails fast on HTTP 500 with server logs", func(t *testing.T) {
				start := time.Now()
				out, _, pid, _, err := runKitCAOInstall(t, kitPath, "500")
				elapsed := time.Since(start)
				if err == nil {
					t.Fatalf("install succeeded despite HTTP 500 from /health:\n%s", out)
				}
				if elapsed > 10*time.Second {
					t.Errorf("install took %s on HTTP 500; expected fast failure", elapsed)
				}
				for _, want := range []string{"500", "TypeError: get_logger"} {
					if !strings.Contains(out, want) {
						t.Errorf("failure output missing %q:\n%s", want, out)
					}
				}
				if !waitForProcessGone(pid, 2*time.Second) {
					t.Errorf("temporary cao-server pid %d still alive after failed health check", pid)
				}
			})

			t.Run("fails fast when cao-server exits before answering", func(t *testing.T) {
				out, _, _, _, err := runKitCAOInstall(t, kitPath, "crash")
				if err == nil {
					t.Fatalf("install succeeded despite cao-server crash:\n%s", out)
				}
				if !strings.Contains(out, "ModuleNotFoundError: simulated broken dependency") {
					t.Errorf("failure output missing crash log:\n%s", out)
				}
			})
		})
	}
}
