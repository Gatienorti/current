package current

import (
	"context"
	"errors"
	"flag"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"go.laravel.com/console"
)

// The developer command builds first, so a broken edit cannot interrupt the
// currently running application. Each new executable has a separate path.
type listenCommand struct {
	options *SupervisorOptions
	target  string
	poll    time.Duration
}

func (*listenCommand) Name() string { return "current:listen" }
func (*listenCommand) Description() string {
	return "Rebuild the Laravel Go application and drain worker pools after source changes"
}
func (*listenCommand) LongRunning() bool { return true }
func (c *listenCommand) Flags(flags *flag.FlagSet) {
	flags.StringVar(&c.target, "package", ".", "Relative Go main package to build")
	flags.DurationVar(&c.poll, "interval", time.Second, "Source polling interval")
}

type watchedSource struct {
	size int64
	mod  time.Time
}

func sourceSnapshot(ctx context.Context, root string) (map[string]watchedSource, error) {
	files := make(map[string]watchedSource)
	visited := 0
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		name := entry.Name()
		if entry.IsDir() && path != root && (strings.HasPrefix(name, ".") || name == "vendor" || name == "testdata" || name == "node_modules" || name == "storage") {
			return filepath.SkipDir
		}
		visited++
		if visited > 100_000 {
			return errors.New("current: source tree exceeds the development watch limit")
		}
		if !entry.Type().IsRegular() ||
			(!strings.HasSuffix(name, ".go") && name != "go.mod" && name != "go.sum" && name != "go.work" && name != "go.work.sum") {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		files[path] = watchedSource{size: info.Size(), mod: info.ModTime()}
		return nil
	})
	return files, err
}

type watchedSupervisor struct {
	process *os.Process
	done    chan error
}

func startWatchedSupervisor(binary string, output *console.Console) (*watchedSupervisor, error) {
	cmd := exec.Command(binary, "current:supervise")
	cmd.Stdout, cmd.Stderr = output.Stdout(), output.Stderr()
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	child := &watchedSupervisor{process: cmd.Process, done: make(chan error, 1)}
	go func() { child.done <- cmd.Wait() }()
	return child, nil
}

func (s *watchedSupervisor) stop(grace time.Duration) error {
	if s == nil {
		return nil
	}
	_ = s.process.Signal(syscall.SIGTERM)
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case err := <-s.done:
		return err
	case <-timer.C:
		// The supervisor also watches its parent. Surface the missing
		// graceful exit and leave the private state for the guarded purge.
		_ = s.process.Kill()
		<-s.done
		return errors.New("current: development supervisor did not confirm shutdown")
	}
}

func (c *listenCommand) Run(ctx context.Context, output *console.Console) error {
	if runtime.GOOS != "linux" || c.poll < 100*time.Millisecond || c.poll > time.Minute ||
		!filepath.IsLocal(c.target) || strings.ContainsAny(c.target, "\r\n") {
		return errors.New("current: specify a local Go package and a 100 ms to 60 s interval on Linux")
	}
	root, err := os.Getwd()
	if err != nil {
		return err
	}
	goTool, err := exec.LookPath("go")
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "current-listen-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	target := "."
	if clean := filepath.Clean(c.target); clean != "." {
		target = "./" + filepath.ToSlash(clean)
	}
	graceSeconds := c.options.GraceSeconds
	if graceSeconds == 0 {
		graceSeconds = 30
	}
	if graceSeconds < 1 || graceSeconds > 86430 {
		return errors.New("current: invalid supervisor shutdown timeout")
	}
	grace := time.Duration(graceSeconds+5) * time.Second
	var child *watchedSupervisor
	defer func() { _ = child.stop(grace) }()
	ticker := time.NewTicker(c.poll)
	defer ticker.Stop()
	var previous map[string]watchedSource
	binary := filepath.Join(dir, "app-a")
	for {
		files, err := sourceSnapshot(ctx, root)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if len(files) == 0 {
			return errors.New("current: no Go application sources found in the working directory")
		}
		if !maps.Equal(previous, files) {
			previous = files
			cmd := exec.CommandContext(ctx, goTool, "build", "-o", binary, target)
			cmd.Stdout, cmd.Stderr = output.Stdout(), output.Stderr()
			if err := cmd.Run(); err != nil {
				if ctx.Err() == nil {
					output.Line("Build failed. Waiting for the next source change.")
				}
			} else {
				if err := child.stop(grace); err != nil {
					child = nil
					return err
				}
				child, err = startWatchedSupervisor(binary, output)
				if err != nil {
					return err
				}
				if filepath.Base(binary) == "app-a" {
					binary = filepath.Join(dir, "app-b")
				} else {
					binary = filepath.Join(dir, "app-a")
				}
			}
		}
		var finished <-chan error
		if child != nil {
			finished = child.done
		}
		select {
		case <-ctx.Done():
			err := child.stop(grace)
			child = nil
			return err
		case err := <-finished:
			child = nil
			return err
		case <-ticker.C:
		}
	}
}
