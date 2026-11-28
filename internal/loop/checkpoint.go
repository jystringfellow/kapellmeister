package loop

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

type lookAt struct{ Ref, Line string }

func (e *Engine) checkpoint(previous string, edits bool) (lookAt, error) {
	if edits {
		if err := e.git("add", "--intent-to-add", "--all"); err != nil {
			return lookAt{}, err
		}
	}
	path, err := e.gitOutput("rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return lookAt{}, err
	}
	path = strings.TrimSpace(path)
	info, err := os.Stat(path)
	if err != nil {
		return lookAt{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return lookAt{}, err
	}
	index, err := os.CreateTemp("", "km-checkpoint-index-")
	if err != nil {
		return lookAt{}, err
	}
	defer os.Remove(index.Name())
	if _, err = index.Write(data); err != nil {
		index.Close()
		return lookAt{}, err
	}
	if err = index.Close(); err != nil {
		return lookAt{}, err
	}
	if err = os.Chtimes(index.Name(), info.ModTime(), info.ModTime()); err != nil {
		return lookAt{}, err
	}
	run := func(args ...string) (string, error) {
		cmd := exec.Command("git", append([]string{"-C", e.Config.Worktree}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+index.Name())
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, &stderr)
		}
		return strings.TrimSpace(string(out)), nil
	}
	if _, err := run("add", "--update"); err != nil {
		return lookAt{}, err
	}
	ref, err := run("write-tree")
	if err != nil {
		return lookAt{}, err
	}
	line := "Checkpoint " + ref + "."
	if previous != "" {
		line += " Run `git diff " + previous + "` to see what changed since the previous checkpoint."
	}
	return lookAt{Ref: ref, Line: line}, nil
}
