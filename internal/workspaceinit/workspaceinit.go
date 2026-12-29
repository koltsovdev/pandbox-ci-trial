package workspaceinit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

const ReceiptPath = ".git/pandbox-provisioning.json"

var operationPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

type Request struct{ Workspace, OperationID, SpecFingerprint, CloneURL, Branch string }
type Receipt struct {
	Version         int    `json:"version"`
	OperationID     string `json:"operation_id"`
	SpecFingerprint string `json:"spec_fingerprint"`
	CloneURL        string `json:"clone_url"`
	Branch          string `json:"branch"`
	Commit          string `json:"commit"`
}

func Run(ctx context.Context, request Request) error {
	if ctx == nil || !operationPattern.MatchString(request.OperationID) || len(request.SpecFingerprint) != 64 || strings.TrimSpace(request.Branch) == "" {
		return errors.New("workspace initialization identity is invalid")
	}
	parsed, err := url.Parse(request.CloneURL)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil {
		return errors.New("workspace clone URL is invalid")
	}
	workspace, err := filepath.Abs(request.Workspace)
	if err != nil {
		return err
	}
	final := filepath.Join(workspace, "repo")
	staging := filepath.Join(workspace, ".pandbox-init-"+request.OperationID)
	if receipt, err := readReceipt(filepath.Join(final, ReceiptPath)); err == nil {
		if receipt.OperationID == request.OperationID && receipt.SpecFingerprint == request.SpecFingerprint && receipt.CloneURL == request.CloneURL && receipt.Branch == request.Branch {
			return validateCheckout(ctx, final, receipt)
		}
		return errors.New("published workspace belongs to another initialization operation")
	}
	if err := ensureEmptyOrMissing(final); err != nil {
		return err
	}
	if receipt, err := readReceipt(filepath.Join(staging, ReceiptPath)); err == nil {
		if receipt.OperationID != request.OperationID || receipt.SpecFingerprint != request.SpecFingerprint {
			return errors.New("staging workspace identity conflict")
		}
		if err := validateCheckout(ctx, staging, receipt); err != nil {
			return err
		}
		return publish(staging, final)
	}
	if _, err := os.Lstat(staging); err == nil {
		return errors.New("incomplete staging workspace is preserved for operator recovery")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := cloneRepository(ctx, request, staging); err != nil {
		return err
	}
	commitBytes, err := exec.CommandContext(ctx, "git", "-C", staging, "rev-parse", "HEAD").Output()
	if err != nil {
		return &initError{checkoutFailed, fmt.Errorf("resolve checkout commit: %w", err)}
	}
	originBytes, err := exec.CommandContext(ctx, "git", "-C", staging, "remote", "get-url", "origin").Output()
	if err != nil || strings.TrimSpace(string(originBytes)) != request.CloneURL {
		return &initError{checkoutFailed, errors.New("cloned repository origin does not match request")}
	}
	receipt := Receipt{Version: 1, OperationID: request.OperationID, SpecFingerprint: request.SpecFingerprint, CloneURL: request.CloneURL, Branch: request.Branch, Commit: strings.TrimSpace(string(commitBytes))}
	return saveAndPublish(staging, final, receipt)
}

// cloneRepository fetches every branch with the standard refspec, so other
// branches can be checked out and fetched in a handed-over workspace.
func cloneRepository(ctx context.Context, request Request, directory string) error {
	command := exec.CommandContext(ctx, "git", "clone", "--branch", request.Branch, "--", request.CloneURL, directory)
	command.Env = append(os.Environ(), "LC_ALL=C")
	// Output keeps a bounded part of stderr. It stays in the sandbox: the
	// manager gets only the exit code.
	_, err := command.Output()
	if err == nil {
		return nil
	}
	code := cloneFailed
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		_, _ = os.Stderr.Write(exit.Stderr)
		code = cloneExitCode(exit.Stderr)
	}
	return &initError{code, fmt.Errorf("clone repository: %w", err)}
}

func saveAndPublish(staging, final string, receipt Receipt) error {
	if err := writeReceipt(filepath.Join(staging, ReceiptPath), receipt); err != nil {
		return &initError{receiptFailed, err}
	}
	return publish(staging, final)
}

func ensureEmptyOrMissing(path string) error {
	entries, err := os.ReadDir(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return errors.New("workspace repository directory is not empty")
	}
	return nil
}
func readReceipt(path string) (Receipt, error) {
	file, err := os.Open(path)
	if err != nil {
		return Receipt{}, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, (64<<10)+1))
	if err != nil {
		return Receipt{}, err
	}
	if len(data) > 64<<10 {
		return Receipt{}, errors.New("receipt exceeds limit")
	}
	var value Receipt
	if err := json.Unmarshal(data, &value); err != nil {
		return Receipt{}, err
	}
	return value, nil
}
func writeReceipt(path string, value Receipt) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err = file.Write(append(data, '\n')); err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err == nil {
		err = closeErr
	}
	if err == nil {
		directory, openErr := os.Open(filepath.Dir(path))
		if openErr != nil {
			return openErr
		}
		err = directory.Sync()
		closeErr = directory.Close()
		if err == nil {
			err = closeErr
		}
	}
	return err
}

func validateCheckout(ctx context.Context, directory string, receipt Receipt) error {
	commit, err := exec.CommandContext(ctx, "git", "-C", directory, "rev-parse", "HEAD").Output()
	if err != nil || strings.TrimSpace(string(commit)) != receipt.Commit {
		return &initError{checkoutFailed, errors.New("workspace checkout does not match its receipt")}
	}
	origin, err := exec.CommandContext(ctx, "git", "-C", directory, "remote", "get-url", "origin").Output()
	if err != nil || strings.TrimSpace(string(origin)) != receipt.CloneURL {
		return &initError{checkoutFailed, errors.New("workspace origin does not match its receipt")}
	}
	return nil
}
func publish(staging, final string) error {
	if err := publishCheckout(staging, final); err != nil {
		return &initError{publishFailed, err}
	}
	return nil
}

func publishCheckout(staging, final string) error {
	if err := ensureEmptyOrMissing(final); err != nil {
		return err
	}
	if err := os.Remove(final); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(staging, final); err != nil {
		return err
	}
	directory, err := os.Open(filepath.Dir(final))
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}
