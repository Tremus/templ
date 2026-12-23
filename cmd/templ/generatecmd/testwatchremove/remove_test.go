package testwatchremove

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/a-h/templ/cmd/templ/generatecmd"
)

// When restartProbeLogEnv is set, the test binary runs as the command that
// templ generate restarts, and appends a line to the named file.
const restartProbeLogEnv = "TEMPL_TEST_RESTART_PROBE_LOG"

const (
	// The watcher and the post-generation handler each wait 100ms for further
	// events, so the watcher is idle if nothing restarts for half a second.
	quietPeriod    = 500 * time.Millisecond
	restartTimeout = 15 * time.Second
)

const goFileContent = "package project\n"

const templFileContent = `package views

templ Hello() {
	<div>Hello</div>
}
`

func TestMain(m *testing.M) {
	if logFileName := os.Getenv(restartProbeLogEnv); logFileName != "" {
		runRestartProbe(logFileName)
		return
	}
	os.Exit(m.Run())
}

// runRestartProbe stays alive until templ generate stops it, as a web server would.
func runRestartProbe(logFileName string) {
	f, err := os.OpenFile(logFileName, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "restart probe: %v\n", err)
		os.Exit(1)
	}
	if _, err = f.WriteString("started\n"); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "restart probe: %v\n", err)
		os.Exit(1)
	}
	if err = f.Close(); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "restart probe: %v\n", err)
		os.Exit(1)
	}
	for {
		time.Sleep(time.Hour)
	}
}

func TestRemovedFilesRestartCommand(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping test in short mode.")
	}

	files := map[string]string{
		"main.go":           goFileContent,
		"notes.txt":         "Not watched.\n",
		"single/deleted.go": goFileContent,
		"single/moved.go":   goFileContent,
		"views/hello.templ": templFileContent,
		"views/other.templ": templFileContent,
	}
	var manyGoFileNames []string
	for dirIndex := range 4 {
		for fileIndex := range 50 {
			name := fmt.Sprintf("package%d/file%d.go", dirIndex, fileIndex)
			files[name] = goFileContent
			manyGoFileNames = append(manyGoFileNames, name)
		}
	}
	for fileIndex := range 50 {
		files[fmt.Sprintf("handlers/file%d.go", fileIndex)] = goFileContent
		files[fmt.Sprintf("handlers/nested/file%d.go", fileIndex)] = goFileContent
	}
	for fileIndex := range 20 {
		files[fmt.Sprintf("pages/page%d.templ", fileIndex)] = templFileContent
	}

	tests := []struct {
		name      string
		change    func(t *testing.T, p *project)
		noRestart bool
		check     func(t *testing.T, p *project)
	}{
		{
			name: "a deleted Go file",
			change: func(t *testing.T, p *project) {
				p.remove(t, "single/deleted.go")
			},
		},
		{
			name: "a Go file moved out of the watched directory",
			change: func(t *testing.T, p *project) {
				p.moveOut(t, "single/moved.go")
			},
		},
		{
			name: "200 Go files deleted at once",
			change: func(t *testing.T, p *project) {
				for _, name := range manyGoFileNames {
					p.remove(t, name)
				}
			},
		},
		{
			name: "a deleted directory of Go files",
			change: func(t *testing.T, p *project) {
				p.removeAll(t, "handlers")
			},
		},
		{
			name: "a deleted templ file",
			change: func(t *testing.T, p *project) {
				p.requireExists(t, "views/hello_templ.go")
				p.remove(t, "views/hello.templ")
			},
			check: func(t *testing.T, p *project) {
				p.requireNotExists(t, "views/hello_templ.go")
				p.requireExists(t, "views/other_templ.go")
			},
		},
		{
			name: "a deleted directory of templ files",
			change: func(t *testing.T, p *project) {
				p.requireExists(t, "pages/page0_templ.go")
				p.removeAll(t, "pages")
			},
		},
		{
			// Restarts are caused by the removal of watched files, not by any change in the directory.
			name: "a deleted unwatched file does not restart the command",
			change: func(t *testing.T, p *project) {
				p.remove(t, "notes.txt")
			},
			noRestart: true,
		},
		{
			name: "a Go file updated after the removals",
			change: func(t *testing.T, p *project) {
				p.write(t, "main.go", goFileContent+"\n// Updated.\n")
			},
		},
	}

	p := startWatch(t, files)
	for _, tt := range tests {
		passed := t.Run(tt.name, func(t *testing.T) {
			restarts := p.restartCount(t)
			tt.change(t, p)
			if tt.noRestart {
				time.Sleep(2 * quietPeriod)
				if actual := p.restartCount(t); actual != restarts {
					t.Errorf("expected the command to have been started %d times, got %d", restarts, actual)
				}
				return
			}
			p.waitForRestart(t, restarts)
			if tt.check != nil {
				tt.check(t, p)
			}
		})
		// The tests share a watcher, so the tests after a failure can't be trusted.
		if !passed {
			break
		}
	}
}

type project struct {
	dir             string
	restartLogName  string
	generateLogging *lockedBuffer
}

func startWatch(t *testing.T, files map[string]string) *project {
	t.Helper()
	p := &project{
		dir:             t.TempDir(),
		restartLogName:  filepath.Join(t.TempDir(), "restarts.log"),
		generateLogging: &lockedBuffer{},
	}
	for name, content := range files {
		p.write(t, name, content)
	}

	// The command is run by a shell in the project directory, so use a relative
	// path. The path of the test binary could contain spaces.
	probeName := "restartprobe"
	if runtime.GOOS == "windows" {
		probeName += ".exe"
	}
	copyFile(t, os.Args[0], filepath.Join(p.dir, probeName))
	t.Setenv(restartProbeLogEnv, p.restartLogName)

	ctx, cancel := context.WithCancel(context.Background())
	generateErr := make(chan error, 1)
	go func() {
		generateErr <- generatecmd.Run(ctx, io.Discard, p.generateLogging, []string{
			"-path", p.dir,
			"-watch",
			"-open-browser=false",
			"-cmd", "." + string(filepath.Separator) + probeName,
		})
	}()
	// Cleanup functions run last in, first out, so the command stops before
	// the temporary directories are removed.
	t.Cleanup(func() {
		cancel()
		if err := <-generateErr; err != nil {
			t.Errorf("templ generate failed: %v", err)
		}
		if t.Failed() {
			t.Logf("templ generate logs:\n%s", p.generateLogging.String())
		}
	})

	p.waitForRestart(t, 0)

	// Prove that the watcher is running before the test removes anything.
	restarts := p.restartCount(t)
	p.write(t, "watchcheck.go", goFileContent)
	p.waitForRestart(t, restarts)
	return p
}

func (p *project) path(name string) string {
	return filepath.Join(p.dir, filepath.FromSlash(name))
}

func (p *project) write(t *testing.T, name, content string) {
	t.Helper()
	fileName := p.path(name)
	if err := os.MkdirAll(filepath.Dir(fileName), 0o755); err != nil {
		t.Fatalf("failed to create directory: %v", err)
	}
	if err := os.WriteFile(fileName, []byte(content), 0o644); err != nil {
		t.Fatalf("failed to write file: %v", err)
	}
}

func (p *project) remove(t *testing.T, name string) {
	t.Helper()
	if err := os.Remove(p.path(name)); err != nil {
		t.Fatalf("failed to remove file: %v", err)
	}
}

func (p *project) removeAll(t *testing.T, name string) {
	t.Helper()
	if err := os.RemoveAll(p.path(name)); err != nil {
		t.Fatalf("failed to remove directory: %v", err)
	}
}

func (p *project) moveOut(t *testing.T, name string) {
	t.Helper()
	target := filepath.Join(t.TempDir(), filepath.Base(name))
	if err := os.Rename(p.path(name), target); err != nil {
		t.Fatalf("failed to move file: %v", err)
	}
}

func (p *project) requireExists(t *testing.T, name string) {
	t.Helper()
	if _, err := os.Stat(p.path(name)); err != nil {
		t.Fatalf("expected %s to exist: %v", name, err)
	}
}

func (p *project) requireNotExists(t *testing.T, name string) {
	t.Helper()
	_, err := os.Stat(p.path(name))
	if err == nil {
		t.Fatalf("expected %s to have been removed, but it exists", name)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("failed to stat %s: %v", name, err)
	}
}

func (p *project) restartCount(t *testing.T) int {
	t.Helper()
	data, err := os.ReadFile(p.restartLogName)
	if errors.Is(err, fs.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatalf("failed to read restart log: %v", err)
	}
	return bytes.Count(data, []byte("\n"))
}

// waitForRestart waits until the command has been started more than previous
// times, and for the watcher to be idle.
func (p *project) waitForRestart(t *testing.T, previous int) {
	t.Helper()
	deadline := time.Now().Add(restartTimeout)
	for p.restartCount(t) <= previous {
		if time.Now().After(deadline) {
			t.Fatalf("the command was not restarted within %v", restartTimeout)
		}
		time.Sleep(10 * time.Millisecond)
	}
	count := p.restartCount(t)
	quietSince := time.Now()
	for time.Since(quietSince) < quietPeriod {
		time.Sleep(10 * time.Millisecond)
		if current := p.restartCount(t); current != count {
			count = current
			quietSince = time.Now()
		}
	}
}

func copyFile(t *testing.T, sourceName, targetName string) {
	t.Helper()
	source, err := os.Open(sourceName)
	if err != nil {
		t.Fatalf("failed to open %s: %v", sourceName, err)
	}
	defer func() {
		_ = source.Close()
	}()
	target, err := os.OpenFile(targetName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	if err != nil {
		t.Fatalf("failed to create %s: %v", targetName, err)
	}
	if _, err = io.Copy(target, source); err != nil {
		_ = target.Close()
		t.Fatalf("failed to copy %s: %v", sourceName, err)
	}
	if err = target.Close(); err != nil {
		t.Fatalf("failed to close %s: %v", targetName, err)
	}
}

type lockedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}
