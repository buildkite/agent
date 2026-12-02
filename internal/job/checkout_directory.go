package job

import (
	"fmt"
	"os"
	"runtime"
	"time"

	"github.com/buildkite/agent/v4/internal/osutil"
	"github.com/buildkite/agent/v4/internal/shell"
)

// checkoutDirectory manages the working directory and the root used to
// confine local hooks and vendored plugins to the checkout. The root stays
// anchored even if a later hook changes the checkout path in the environment.
type checkoutDirectory struct {
	root *os.Root
}

func (d *checkoutDirectory) create(sh *shell.Shell) error {
	path, _ := sh.Env.Get("BUILDKITE_BUILD_CHECKOUT_PATH")
	if !osutil.FileExists(path) {
		sh.Commentf("Creating %q", path)
		// Actual permissions are reduced by the umask.
		if err := os.MkdirAll(path, 0o777); err != nil {
			return err
		}
	}

	if err := d.refreshRoot(sh, path); err != nil {
		return err
	}
	if sh.Getwd() != path {
		return sh.Chdir(path)
	}
	return nil
}

func (d *checkoutDirectory) refreshRoot(sh *shell.Shell, path string) error {
	if d.root != nil {
		if err := d.root.Close(); err != nil {
			sh.Warningf("unable to close existing checkoutRoot during refreshCheckoutRoot: %w", err)
		}
	}
	if err := d.openRoot(path); err != nil {
		return fmt.Errorf("opening checkout path as root: %w", err)
	}
	return nil
}

func (d *checkoutDirectory) openRoot(path string) error {
	root, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	runtime.AddCleanup(d, func(r *os.Root) { _ = r.Close() }, root)
	d.root = root
	return nil
}

func (d *checkoutDirectory) remove(sh *shell.Shell) error {
	path, _ := sh.Env.Get("BUILDKITE_BUILD_CHECKOUT_PATH")
	if d.root != nil {
		_ = d.root.Close()
		d.root = nil
	}

	// on windows, sometimes removing large dirs can fail for various reasons
	// for instance having files open (see https://github.com/golang/go/issues/20841)
	for range 10 {
		sh.Commentf("Removing %s", path)
		if err := os.RemoveAll(path); err != nil {
			sh.Errorf("Failed to remove \"%s\" (%s)", path, err)
		} else {
			if _, err := os.Stat(path); os.IsNotExist(err) {
				return nil
			} else {
				sh.Errorf("Failed to remove %s", path)
			}
		}
		sh.Commentf("Waiting 10 seconds")
		<-time.After(time.Second * 10)
	}

	return fmt.Errorf("failed to remove %s", path)
}
