package syncbundlebuild

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/DeanStr/readyci-cli/pkg/syncbundle"
)

var ErrNotGitRepository = errors.New("not a git repository")
var ErrUnsupportedRepository = errors.New("unsupported repository content")

func gitOutput(ctx context.Context, root string, args ...string) ([]byte, error) {
	cmd := gitReadCommand(ctx, root, args...)
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return nil, fmt.Errorf("git %s failed: %s", strings.Join(args, " "), strings.TrimSpace(string(exitErr.Stderr)))
		}
		return nil, err
	}
	return out, nil
}

func gitOutputAllowFailure(ctx context.Context, root string, args ...string) ([]byte, error) {
	cmd := gitReadCommand(ctx, root, args...)
	return cmd.Output()
}

// Source inspection never runs repository hooks or implicitly downloads
// missing objects from a partial clone, including inside recursive submodules.
func gitReadCommand(ctx context.Context, root string, args ...string) *exec.Cmd {
	cmdArgs := append([]string{"-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null", "-c", "protocol.allow=never", "-C", root}, args...)
	cmd := exec.CommandContext(ctx, "git", cmdArgs...)
	cmd.Env = append(os.Environ(), "GIT_NO_LAZY_FETCH=1", "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "GIT_NO_REPLACE_OBJECTS=1")
	return cmd
}

func gitObjects(ctx context.Context, root string, objectIDs []string, consume func(string, int64, io.Reader) error) error {
	if len(objectIDs) == 0 {
		return nil
	}
	uniqueIDs := make([]string, 0, len(objectIDs))
	seen := make(map[string]struct{}, len(objectIDs))
	for _, objectID := range objectIDs {
		if _, ok := seen[objectID]; ok {
			continue
		}
		seen[objectID] = struct{}{}
		uniqueIDs = append(uniqueIDs, objectID)
	}
	cmd := gitReadCommand(ctx, root, "cat-file", "--batch")
	cmd.Stdin = strings.NewReader(strings.Join(uniqueIDs, "\n") + "\n")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	abort := func(cause error) error {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return cause
	}

	reader := bufio.NewReader(stdout)
	for _, requestedID := range uniqueIDs {
		header, err := reader.ReadString('\n')
		if err != nil {
			return abort(fmt.Errorf("read git object %s header: %w", requestedID, err))
		}
		fields := strings.Fields(header)
		if len(fields) != 3 || fields[0] != requestedID || fields[1] != "blob" {
			return abort(fmt.Errorf("git object %s returned invalid batch header %q", requestedID, strings.TrimSpace(header)))
		}
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || size < 0 || size > int64(int(^uint(0)>>1)) {
			return abort(fmt.Errorf("git object %s returned invalid size %q", requestedID, fields[2]))
		}
		body := &io.LimitedReader{R: reader, N: size}
		if err := consume(requestedID, size, body); err != nil {
			return abort(fmt.Errorf("read git object %s body: %w", requestedID, err))
		}
		if body.N != 0 {
			return abort(fmt.Errorf("git object %s body was not fully consumed", requestedID))
		}
		separator, err := reader.ReadByte()
		if err != nil {
			return abort(fmt.Errorf("read git object %s separator: %w", requestedID, err))
		}
		if separator != '\n' {
			return abort(fmt.Errorf("git object %s returned invalid separator", requestedID))
		}
	}
	if err := cmd.Wait(); err != nil {
		message := strings.TrimSpace(stderr.String())
		if message == "" {
			return fmt.Errorf("git cat-file --batch failed: %w", err)
		}
		return fmt.Errorf("git cat-file --batch failed: %w: %s", err, message)
	}
	return nil
}

func repositoryRoot(ctx context.Context, cwd string) (string, error) {
	out, err := gitOutputAllowFailure(ctx, cwd, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", ErrNotGitRepository
	}
	return strings.TrimSpace(string(out)), nil
}

func gitHead(ctx context.Context, root string) string {
	out, err := gitOutputAllowFailure(ctx, root, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func gitBranch(ctx context.Context, root string) string {
	out, err := gitOutputAllowFailure(ctx, root, "branch", "--show-current")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func gitStatusDirty(ctx context.Context, root string) bool {
	out, err := gitOutputAllowFailure(ctx, root, "status", "--porcelain")
	if err != nil {
		return false
	}
	return len(bytes.TrimSpace(out)) > 0
}

func splitNUL(out []byte) []string {
	raw := bytes.Split(out, []byte{0})
	values := make([]string, 0, len(raw))
	for _, item := range raw {
		if len(item) == 0 {
			continue
		}
		values = append(values, string(item))
	}
	return values
}

// CheckGitDescribe validates the current checkout for setup preview. The
// actual upload always resolves the description again at its pinned revision.
func CheckGitDescribe(ctx context.Context, root, changeMode string) error {
	_, err := GitDescribe(ctx, root, gitHead(ctx, root), changeMode)
	return err
}

// GitDescribe uses the same pinned revision as the baseline. Untracked files
// (including a new .readyci.yml) don't make a Git release dirty.
func GitDescribe(ctx context.Context, root, head, changeMode string) (string, error) {
	if head == "" {
		return "", fmt.Errorf("a committed Git HEAD is required")
	}
	shallow, err := gitOutput(ctx, root, "rev-parse", "--is-shallow-repository")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(string(shallow)) != "false" {
		return "", fmt.Errorf("shallow checkout: use a complete checkout with tags (git fetch --unshallow --tags)")
	}
	// Versioning tools shorten the object ID themselves. Git's default
	// abbreviation can truncate their input or vary by checkout.
	out, err := gitOutput(ctx, root, "describe", "--tags", "--long", "--abbrev="+strconv.Itoa(len(head)), "--match", "*[0-9]*", head)
	if err != nil {
		return "", fmt.Errorf("need a reachable version tag in local history (git fetch --tags): %w", err)
	}
	description := strings.TrimSuffix(string(out), "\n")
	args := []string{"diff", "--quiet", "--no-ext-diff", "--no-textconv"}
	if changeMode == syncbundle.ChangeModeStaged {
		args = append(args, "--cached")
	}
	args = append(args, head, "--")
	if err := gitReadCommand(ctx, root, args...).Run(); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			return "", fmt.Errorf("check tracked changes: %w", err)
		}
		description += "-dirty"
	}
	return description, nil
}
