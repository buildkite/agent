package job

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/buildkite/agent/v4/agent/plugin"
	"github.com/buildkite/agent/v4/internal/experiments"
	"github.com/buildkite/agent/v4/internal/job/hook"
	"github.com/buildkite/agent/v4/internal/shell"
	"github.com/buildkite/agent/v4/jobapi"
	"github.com/buildkite/roko"
	"github.com/buildkite/shellwords"
	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/qri-io/jsonschema"
)

type pluginCheckout struct {
	*plugin.Plugin
	*plugin.Definition

	// Root is the *os.Root for the checkout directory containing
	// the plugin. This is the plugin repo itself for normal plugins, and
	// the build checkout for vendored plugins.
	Root *os.Root

	// PluginDir is the path within Root that contains the plugin.
	// This is usually "." for normal plugins, and usually some subpath for
	// vendored plugins.
	PluginDir string

	// HooksDir is the path within Root that contains the plugins hooks.
	// This should be equivalent to filepath.Join(PluginDir, "hooks").
	HooksDir string
}

// pluginSource identifies a plugin in captured errors as the step refers to
// it, such as "github.com/acme/thing-buildkite-plugin#v1.2.0". Plugin parsing
// keeps repository credentials out of the location.
func pluginSource(p *plugin.Plugin) string {
	if p.Version == "" {
		return p.Location
	}
	return p.Location + "#" + p.Version
}

func (e *Executor) hasPlugins() bool {
	return e.Plugins != ""
}

func (e *Executor) preparePlugins(ctx context.Context) error {
	if !e.hasPlugins() {
		return nil
	}

	e.shell.Headerf("Preparing plugins")

	if e.Debug {
		e.shell.Commentf("Plugin JSON is %s", e.Plugins)
	}

	// Check if we can run plugins (disabled via --no-plugins)
	if !e.PluginsEnabled {
		flag := "--no-plugins"
		if !e.LocalHooksEnabled {
			flag = "--no-local-hooks"
		} else if !e.CommandEval {
			flag = "--no-command-eval"
		}
		captureJobError(ctx, e.shell, "buildkite.plugins_rejected",
			fmt.Sprintf("The step uses plugins, but this agent was started with `%s`, which disables them. Remove the plugins from the step, or run it on agents that allow plugins, such as another queue.", flag))
		return fmt.Errorf("plugins have been disabled on this agent with `%s`", flag)
	}

	var err error
	e.plugins, err = plugin.CreateFromJSON(e.Plugins)
	if err != nil {
		// Parse errors can quote a plugin's location or configuration, with
		// credentials that masking cannot find, such as a password containing a
		// space or "/". Leave the error to the job log.
		captureJobError(ctx, e.shell, "buildkite.plugin_definition_invalid",
			"The step's plugins could not be parsed. Fix the plugins in the step; the job log has the parse error.")
		return fmt.Errorf("failed to parse a plugin definition: %w", err)
	}

	if e.Debug {
		e.shell.Commentf("Parsed %d plugins", len(e.plugins))
	}

	return nil
}

func (e *Executor) validatePluginCheckout(ctx context.Context, checkout *pluginCheckout) error {
	if !e.PluginValidation {
		return nil
	}

	if checkout.Definition == nil {
		if e.Debug {
			e.shell.Commentf("Parsing plugin definition for %s from %s", checkout.Plugin.Name(), checkout.PluginDir)
		}

		// parse the plugin definition from the plugin checkout dir
		def, err := plugin.LoadDefinitionFromDir(checkout.Root, checkout.PluginDir)
		if errors.Is(err, plugin.ErrDefinitionNotFound) {
			e.shell.Warningf("Failed to find plugin definition for plugin %s", checkout.Plugin.Name())
			return nil
		}
		if err != nil {
			fix := "Fix the plugin's definition, or use a version of the plugin whose definition is valid."
			captureJobError(ctx, e.shell, "buildkite.plugin_definition_file_invalid", jobapi.CapturedErrorMessage(
				fmt.Sprintf("The definition of plugin %s, in its plugin.json, plugin.yaml, or plugin.yml, could not be read: %v. %s", pluginSource(checkout.Plugin), err, fix),
				"A plugin's definition, in its plugin.json, plugin.yaml, or plugin.yml, could not be read. "+fix))
			return err
		}
		checkout.Definition = def
	}

	val := &plugin.Validator{}
	result := val.Validate(ctx, checkout.Definition, checkout.Plugin.Configuration)

	if !result.Valid() {
		e.shell.Headerf("Plugin validation failed for %q", checkout.Plugin.Name())
		json, _ := json.Marshal(checkout.Plugin.Configuration)
		e.shell.Commentf("Plugin configuration JSON is %s", json)
		e.capturePluginValidationErrors(ctx, checkout.Plugin, result)
		return result
	}

	e.shell.Commentf("Valid plugin configuration for %q", checkout.Plugin.Name())
	return nil
}

// capturePluginCheckoutError reports why a plugin could not be checked out.
// When Git failed, it reports Git's output, which says why, rather than err.
// The Job API masks URL credentials and query strings in either.
func (e *Executor) capturePluginCheckoutError(ctx context.Context, p *plugin.Plugin, err error) {
	if shell.IsExitError(err) {
		fix := "Check that the repository exists, this agent can access it, and the version is a tag, branch, or commit in it."
		message := jobapi.CapturedErrorMessage(
			fmt.Sprintf("Git could not check out plugin %s from %s at version %q. %s", p.Name(), p.Location, p.Version, fix),
			fmt.Sprintf("Git could not check out plugin %s. %s", p.Name(), fix))
		captureJobError(ctx, e.shell, "buildkite.plugin_checkout_failed", e.withRecentOutput(message))
		return
	}
	captureJobError(ctx, e.shell, "buildkite.plugin_checkout_failed", jobapi.CapturedErrorMessage(
		fmt.Sprintf("The agent could not check out plugin %s: %v.", pluginSource(p), err),
		fmt.Sprintf("The agent could not check out plugin %s.", p.Name())))
}

// schemaErrorRules turn schema validation messages into ones without the
// invalid value, which can be an unregistered secret, or which the schema
// library cuts short so a registered one escapes redaction. The values left
// come from the plugin's schema.
var schemaErrorRules = []struct {
	pattern     *regexp.Regexp
	replacement string
}{
	{regexp.MustCompile(`^(additional (items|properties) are not allowed|unevaluated (items|properties) are not allowed|did Not match any specified AnyOf schemas|did not match any of the specified OneOf schemas|matched more than one specified OneOf schemas|result was valid, \('not'\) expected invalid)$`), "$0"},
	{regexp.MustCompile(`^(\d+ object Properties (below|exceed) \d+ (minimum|maximum)|(array length|contained items) \d+ (below|bellow|exceeds) \d+ (minimum items|min|max))$`), "$0"},
	{regexp.MustCompile(`^(must be (a multiple of|greater than or equal to|less than or equal to) \S+|should be one of .*|must equal .*|must contain at least one of: .*|"[^"]*" (property|value) is required|type should be .*, got [a-z]+)$`), "$0"},
	{regexp.MustCompile(`^\S+ must be (greater|less) than (\S+)$`), "must be $1 than $2"},
	{regexp.MustCompile(`^(max length of \d+ characters exceeded|min length of \d+ characters required): `), "$1"},
	{regexp.MustCompile(`^regexp pattern .* mismatch on string: `), "does not match the required pattern"},
	{regexp.MustCompile(`^invalid (\S+): `), "is not a valid $1"},
	{regexp.MustCompile(`^array items must be unique\.`), "array items must be unique"},
}

// schemaErrorMessage describes a schema validation failure without the
// invalid value, falling back to a generic message for unknown forms.
func schemaErrorMessage(message string) string {
	for _, rule := range schemaErrorRules {
		if loc := rule.pattern.FindStringSubmatchIndex(message); loc != nil {
			return string(rule.pattern.ExpandString(nil, rule.replacement, message, loc))
		}
	}
	return "does not match the schema"
}

// capturePluginValidationErrors reports commands a plugin requires that the
// agent lacks separately from configuration that does not match the plugin's
// schema, because the fixes differ.
func (e *Executor) capturePluginValidationErrors(ctx context.Context, p *plugin.Plugin, result plugin.ValidateResult) {
	source := pluginSource(p)
	var missing, invalid []string
	for _, err := range result.Unwrap() {
		keyErr := jsonschema.KeyError{}
		switch {
		case errors.Is(err, plugin.ErrCommandNotInPATH):
			missing = append(missing, strings.TrimSuffix(err.Error(), " "+plugin.ErrCommandNotInPATH.Error()))
		case errors.As(err, &keyErr) && keyErr.PropertyPath != "":
			invalid = append(invalid, keyErr.PropertyPath+": "+schemaErrorMessage(keyErr.Message))
		case errors.As(err, &keyErr):
			invalid = append(invalid, schemaErrorMessage(keyErr.Message))
		default:
			invalid = append(invalid, "the configuration could not be checked against the schema")
		}
	}
	if len(missing) > 0 {
		fix := "Install them on the agent, or run the step on agents that have them, such as another queue."
		captureJobError(ctx, e.shell, "buildkite.plugin_requirement_not_found", jobapi.CapturedErrorMessage(
			fmt.Sprintf("Plugin %s needs commands that are not in this agent's PATH: %s. %s", source, strings.Join(missing, ", "), fix),
			fmt.Sprintf("Plugin %s needs commands that are not in this agent's PATH. %s", p.Name(), fix)))
	}
	if len(invalid) > 0 {
		fix := "Fix the configuration in the step."
		captureJobError(ctx, e.shell, "buildkite.plugin_configuration_invalid", jobapi.CapturedErrorMessage(
			fmt.Sprintf("The step's configuration for plugin %s does not match the plugin's schema: %s. %s", source, strings.Join(invalid, "; "), fix),
			fmt.Sprintf("The step's configuration for plugin %s does not match the plugin's schema. %s", p.Name(), fix)))
	}
}

// PluginPhase is where plugins that weren't filtered in the Environment phase are
// checked out and made available to later phases
func (e *Executor) PluginPhase(ctx context.Context) error {
	if len(e.plugins) == 0 {
		if e.Debug {
			e.shell.Commentf("Skipping plugin phase")
		}
		return nil
	}

	// If the same plugin is used multiple times, only check it out once.
	checkoutsByLabel := make(map[string]*pluginCheckout)
	checkouts := []*pluginCheckout{}

	// Checkout and validate plugins that aren't vendored
	for _, p := range e.plugins {
		if p.Vendored {
			if e.Debug {
				e.shell.Commentf("Skipping vendored plugin %s", p.Name())
			}
			continue
		}

		// Already checked out (in this job)?
		if checkout := checkoutsByLabel[p.Label()]; checkout != nil {
			checkout2 := *checkout
			checkout2.Plugin = p
			checkouts = append(checkouts, &checkout2)
			continue
		}

		e.resetRecentOutput()
		checkout, err := e.checkoutPlugin(ctx, p)
		if err != nil {
			e.capturePluginCheckoutError(ctx, p, err)
			return fmt.Errorf("failed to checkout plugin %s: %w", p.Name(), err)
		}

		err = e.validatePluginCheckout(ctx, checkout)
		if err != nil {
			return err
		}

		checkoutsByLabel[p.Label()] = checkout
		checkouts = append(checkouts, checkout)
	}

	// Store the checkouts for future use
	e.pluginCheckouts = checkouts

	// Create a reversed copy of the slice
	e.pluginCheckoutsReversed = slices.Clone(e.pluginCheckouts)
	slices.Reverse(e.pluginCheckoutsReversed)

	// Now we can run plugin environment hooks too
	return e.executePluginHook(ctx, "environment", checkouts)
}

// VendoredPluginPhase is where plugins that are included in the
// checked out code are added
func (e *Executor) VendoredPluginPhase(ctx context.Context) error {
	if !e.hasPlugins() {
		return nil
	}

	vendoredCheckouts := []*pluginCheckout{}

	// Validate vendored plugins
	for _, p := range e.plugins {
		if !p.Vendored {
			continue
		}

		// Check that the plugin exists in the checkout.
		root := e.checkoutDir.root
		if fi, err := root.Stat(p.Location); err != nil || !fi.IsDir() {
			captureJobError(ctx, e.shell, "buildkite.vendored_plugin_invalid", jobapi.CapturedErrorMessage(
				fmt.Sprintf("The step uses vendored plugin %s, but %s is not a directory in the checked-out repository. Commit the plugin at that path, or fix the path in the step.", p.Name(), p.Location),
				fmt.Sprintf("The step uses vendored plugin %s, but its path is not a directory in the checked-out repository. Commit the plugin at that path, or fix the path in the step.", p.Name())))
			return fmt.Errorf("vendored plugin path %q must be a directory within the checked-out repository: %w", p.Location, err)
		}

		// Similarly, check that the plugin's hooks exists in the checkout.
		hooksPath := filepath.Join(p.Location, "hooks")
		if fi, err := root.Stat(hooksPath); err != nil || !fi.IsDir() {
			captureJobError(ctx, e.shell, "buildkite.vendored_plugin_invalid", jobapi.CapturedErrorMessage(
				fmt.Sprintf("The step uses vendored plugin %s, but %s has no hooks directory in the checked-out repository. A plugin's hooks must be in a hooks directory at its root.", p.Name(), p.Location),
				fmt.Sprintf("The step uses vendored plugin %s, but it has no hooks directory in the checked-out repository. A plugin's hooks must be in a hooks directory at its root.", p.Name())))
			return fmt.Errorf("vendored plugin hooks path %q must be a directory within the checked-out repository: %w", hooksPath, err)
		}

		checkout := &pluginCheckout{
			Plugin:    p,
			Root:      root,
			PluginDir: p.Location,
			HooksDir:  hooksPath,
		}

		if err := e.validatePluginCheckout(ctx, checkout); err != nil {
			return err
		}

		vendoredCheckouts = append(vendoredCheckouts, checkout)
	}

	// Finally append our vendored checkouts to the rest for subsequent hooks
	e.pluginCheckouts = append(e.pluginCheckouts, vendoredCheckouts...)

	// Create a reversed copy of the slice
	e.pluginCheckoutsReversed = slices.Clone(e.pluginCheckouts)
	slices.Reverse(e.pluginCheckoutsReversed)

	// Now we can run plugin environment hooks too
	return e.executePluginHook(ctx, "environment", vendoredCheckouts)
}

// Hook types that we should only run one of, but a long-standing bug means that
// we allowed more than one to run (for plugins).
var strictSingleHookTypes = map[string]bool{
	"command":  true,
	"checkout": true,
}

// Executes a named hook on plugins that have it
func (e *Executor) executePluginHook(ctx context.Context, name string, checkouts []*pluginCheckout) error {
	// Command and checkout hooks are a little different, in that we only execute
	// the first one we see. We run the first one, and output a warning for all
	// the subsequent ones.
	hookTypeSeen := make(map[string]bool)

	for i, p := range checkouts {
		// The plugin's hooks must exist within the plugin checkout root.
		hookPath, err := hook.Find(p.Root, p.HooksDir, name)
		if errors.Is(err, os.ErrNotExist) {
			continue // this plugin does not implement this hook
		}
		if err != nil {
			return err
		}

		if strictSingleHookTypes[name] && hookTypeSeen[name] {
			if e.StrictSingleHooks {
				e.shell.Warningf("Ignoring additional %s hook (%s plugin, position %d)",
					name, p.Plugin.Name(), i+1)
				continue
			} else {
				e.shell.Warningf("The additional %s hook (%s plugin, position %d) "+
					"will be ignored in a future version of the agent. To enforce "+
					"single %s hooks now, pass the --strict-single-hooks flag, set "+
					"the environment variable BUILDKITE_STRICT_SINGLE_HOOKS=true, "+
					"or set strict-single-hooks=true in your agent configuration",
					name, p.Plugin.Name(), i+1, name)
			}
		}
		hookTypeSeen[name] = true

		envMap, err := p.ConfigurationToEnvironment()
		if err != nil {
			e.shell.Warningf("Error configuring plugin environment: %s", err)
		}

		var pluginIndex *int
		if len(e.jobTimingPluginIndices) > 0 {
			if index := slices.Index(e.plugins, p.Plugin); index >= 0 && index < len(e.jobTimingPluginIndices) {
				pluginIndex = &e.jobTimingPluginIndices[index]
			}
		}
		if err := e.executeHook(ctx, HookConfig{
			Scope:       HookScopePlugin,
			Name:        name,
			Path:        hookPath,
			Env:         envMap,
			PluginName:  p.DisplayName(),
			PluginID:    p.Plugin.Name(),
			PluginIndex: pluginIndex,
			SpanAttributes: map[string]string{
				"plugin.name":        p.Plugin.Name(),
				"plugin.version":     p.Version,
				"plugin.location":    p.Location,
				"plugin.is_vendored": strconv.FormatBool(p.Vendored),
			},
		}); err != nil {
			return err
		}
	}

	return nil
}

// hasPluginHook reports if any plugin has a hook by this name.
func (e *Executor) hasPluginHook(name string) bool {
	return slices.ContainsFunc(e.pluginCheckouts, func(p *pluginCheckout) bool {
		_, err := hook.Find(p.Root, p.HooksDir, name)
		return err == nil
	})
}

// Checkout a given plugin to the plugins directory and return that directory. Each agent worker
// will checkout the plugin to a different directory, so that they don't conflict with each other.
// Because the plugin directory is unique to the agent worker, we don't lock it. However, if
// multiple agent workers have access to the plugin directory, they need to have different names.
func (e *Executor) checkoutPlugin(ctx context.Context, p *plugin.Plugin) (*pluginCheckout, error) {
	// Make sure we have a plugin path before trying to do anything
	if e.PluginsPath == "" {
		return nil, fmt.Errorf("can't checkout plugin without a `plugins-path`")
	}

	id, err := p.Identifier()
	if err != nil {
		return nil, err
	}

	pluginParentDir := filepath.Join(e.PluginsPath, e.AgentName)

	// Ensure the parent of the plugin directory exists, otherwise we can't move the temp git repo dir
	// into it. The actual file permissions will be reduced by umask, and won't be 0o777 unless the
	// user has manually changed the umask to 0o000
	if err := os.MkdirAll(pluginParentDir, 0o777); err != nil {
		return nil, err
	}

	// Get the subdirectory path if specified in the plugin location
	subdir, err := p.RepositorySubdirectory()
	if err != nil {
		return nil, fmt.Errorf("failed to get repository subdirectory: %w", err)
	}

	// Create a path to the plugin
	pluginDirectory := filepath.Join(pluginParentDir, id)
	pluginGitDirectory := filepath.Join(pluginDirectory, ".git")
	checkout := &pluginCheckout{
		Plugin:    p,
		PluginDir: ".",
		HooksDir:  "hooks",
	}

	// If there's a subdirectory, we'll adjust the paths accordingly
	if subdir != "" {
		checkout.PluginDir = subdir
		checkout.HooksDir = filepath.Join(subdir, "hooks")
	}
	if e.Debug {
		e.shell.Commentf("Plugin checkout paths - PluginDir: %q, HooksDir: %q", checkout.PluginDir, checkout.HooksDir)
	}

	// Route zip plugins to zip handler
	if p.IsZipPlugin() {
		if !experiments.IsEnabled(ctx, experiments.ZipPlugins) {
			return nil, fmt.Errorf("zip plugins require the %q experiment to be enabled", experiments.ZipPlugins)
		}
		e.shell.Commentf("Plugin %q will be downloaded as zip archive", p.DisplayName())
		return checkout, e.checkoutZipPlugin(ctx, p, checkout, pluginDirectory)
	}

	if strings.HasPrefix(p.Version, "-") {
		return nil, errors.New("plugin version must not start with '-'")
	}

	// If there is already a clone, the user may want to ensure it's fresh (e.g., by setting
	// BUILDKITE_PLUGINS_ALWAYS_CLONE_FRESH=true).
	//
	// Neither of the obvious options here is very nice.  Either we git-fetch and git-checkout on
	// existing repos, which is probably fast, but it's _surprisingly hard_ to write a really robust
	// chain of Git commands that'll definitely get you a clean version of a given upstream branch
	// ref (the branch might have been force-pushed, the checkout might have become dirty and
	// unmergeable, etc.).  Plus, then we're duplicating a bunch of fetch/checkout machinery.
	// Alternatively, we can DRY it up and simply `rm -rf` the plugin directory if it exists, but
	// that means a potentially slow and unnecessary clone on every build step.  Sigh.  I think the
	// tradeoff is favourable for just blowing away an existing clone if we want least-hassle
	// guarantee that the user will get the latest version of their plugin branch/tag/whatever.
	if e.PluginsAlwaysCloneFresh {
		_, statErr := os.Stat(pluginDirectory)
		if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return nil, fmt.Errorf("checking plugin directory %q: %w", pluginDirectory, statErr)
		}
		if statErr == nil {
			e.shell.Commentf("BUILDKITE_PLUGINS_ALWAYS_CLONE_FRESH is true; removing previous checkout of plugin %s", p.Label())
			if err := os.RemoveAll(pluginDirectory); err != nil {
				e.shell.Errorf("Oh no, something went wrong removing %s", pluginDirectory)
				return nil, err
			}
		}
	}

	// Does the .git directory exist? (i.e. it's already checked out?)
	_, statErr := os.Stat(pluginGitDirectory)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return nil, fmt.Errorf("checking plugin git directory %q: %w", pluginGitDirectory, statErr)
	}
	var headCommit string
	if statErr == nil {
		// Kubernetes command containers share the checkout container's plugins
		// but may lack Git. They can't repair an invalid checkout by recloning.
		_, lookupErr := e.shell.AbsolutePath("git")
		withoutGit := errors.Is(lookupErr, exec.ErrNotFound) && !e.includePhase("checkout")
		if withoutGit {
			headCommit, err = validatePluginWithoutGit(p, pluginDirectory)
		} else {
			headCommit, err = e.validatePluginCache(ctx, p, pluginDirectory)
		}
		if err != nil {
			if withoutGit {
				return nil, fmt.Errorf("validating cached plugin without git: %w", err)
			}
			e.shell.Commentf("Removing cached plugin %q: %v", p.Label(), err)
			if err := os.RemoveAll(pluginDirectory); err != nil {
				return nil, fmt.Errorf("removing invalid plugin checkout: %w", err)
			}
			statErr = os.ErrNotExist
		}
	}
	if statErr == nil {
		e.shell.Commentf("Plugin %q already checked out (%.7s)", p.Label(), headCommit)

		// Open the plugin directory as the checkout root.
		pluginRoot, err := os.OpenRoot(pluginDirectory)
		if err != nil {
			return nil, fmt.Errorf("opening plugin directory as a root: %w", err)
		}
		runtime.AddCleanup(checkout, func(r *os.Root) { _ = r.Close() }, pluginRoot)
		checkout.Root = pluginRoot

		// Ensure hooks is a directory that exists within the checkout.
		if fi, err := pluginRoot.Stat(checkout.HooksDir); err != nil || !fi.IsDir() {
			return nil, fmt.Errorf("%q was not a directory within the %q plugin: %w", checkout.HooksDir, checkout.Plugin.Name(), err)
		}
		return checkout, nil
	}

	e.shell.Commentf("Plugin %q will be checked out to %q", p.DisplayName(), pluginDirectory)

	repo, err := p.Repository()
	if err != nil {
		return nil, err
	}

	// Make the directory. Use a random name that _doesn't_ look like a plugin
	// name, to avoid the `cd ...` line looking like it contains the final path.
	e.shell.Promptf("mktemp -dp %s", shellwords.Quote(e.PluginsPath))
	tempDir, err := os.MkdirTemp(e.PluginsPath, "")
	if err != nil {
		return nil, err
	}

	// Switch to the plugin directory
	e.shell.Commentf("Switching to the temporary plugin directory")
	previousWd := e.shell.Getwd()
	if err := e.shell.Chdir(tempDir); err != nil {
		return nil, err
	}
	// Switch back to the previous working directory
	defer func() {
		if err := e.shell.Chdir(previousWd); err != nil && e.Debug {
			e.shell.Errorf("failed to switch back to previous working directory: %v", err)
		}
	}()

	args := []string{"clone", "-v"}

	if e.GitSubmodules {
		// "--recursive" was added in Git 1.6.5, and is an alias to
		// "--recurse-submodules" from Git 2.13.
		args = append(args, "--recursive")
	}

	args = append(args, "--", repo, ".")

	// Plugin clones shouldn't use custom GitCloneFlags
	err = roko.NewRetrier(
		roko.WithMaxAttempts(3),
		roko.WithStrategy(roko.Constant(2*time.Second)),
	).DoWithContext(ctx, func(r *roko.Retrier) error {
		return e.shell.Command("git", args...).Run(ctx, e.teeRecentOutput())
	})
	if err != nil {
		return nil, err
	}

	// Switch to the version if we need to
	if p.Version != "" {
		e.shell.Commentf("Checking out `%s`", p.Version)
		// A trailing -- prevents Git from treating an unknown revision as a path.
		if err = e.shell.Command("git", "-c", "advice.detachedHead=false", "checkout", "-f", pluginCheckoutRevision(p.Version), "--").Run(ctx, e.teeRecentOutput()); err != nil {
			return nil, err
		}
	}

	e.shell.Commentf("Moving temporary plugin directory to final location")
	e.shell.Promptf("mv %s %s", shellwords.Quote(tempDir), shellwords.Quote(pluginDirectory))
	err = os.Rename(tempDir, pluginDirectory)
	if err != nil {
		return nil, err
	}

	// Open the plugin directory (that we just moved into position) as the
	// checkout root.
	pluginRoot, err := os.OpenRoot(pluginDirectory)
	if err != nil {
		return nil, fmt.Errorf("opening plugin directory as a root: %w", err)
	}
	runtime.AddCleanup(checkout, func(r *os.Root) { _ = r.Close() }, pluginRoot)
	checkout.Root = pluginRoot

	// Ensure hooks is a directory that exists within the checkout.
	if fi, err := pluginRoot.Stat(checkout.HooksDir); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("%q was not a directory within the %q plugin: %w", checkout.HooksDir, checkout.Plugin.Name(), err)
	}

	return checkout, nil
}

func validatePluginOrigin(p *plugin.Plugin, origin string) error {
	repository, err := p.Repository()
	if err != nil {
		return err
	}
	gotURL, err := parseGittableURL(strings.TrimSpace(origin))
	if err != nil {
		return errors.New("invalid cached plugin origin")
	}
	wantURL, err := parseGittableURL(repository)
	if err != nil {
		return errors.New("invalid requested plugin repository")
	}
	// Credentials can change without changing the source. Never include them in
	// cache mismatch messages.
	gotURL.User, wantURL.User = nil, nil
	if gotURL.String() != wantURL.String() {
		return errors.New("cached plugin origin does not match requested repository")
	}
	return nil
}

// Resolve moving branches and tags locally. PluginsAlwaysCloneFresh controls
// whether upstream updates are picked up.
func cachedPluginRevision(p *plugin.Plugin) string {
	if p.Version == "" {
		return "refs/remotes/origin/HEAD"
	}
	return p.Version
}

func validatePluginWithoutGit(p *plugin.Plugin, directory string) (string, error) {
	repo, err := git.PlainOpen(directory)
	if err != nil {
		return "", errors.New("cannot open cached plugin repository")
	}
	cfg, err := repo.Config()
	if err != nil {
		return "", errors.New("cannot read cached plugin config")
	}
	if err := validatePluginOrigin(p, cfg.Raw.Section("remote").Subsection("origin").Option("url")); err != nil {
		return "", err
	}
	head, err := repo.Head()
	if err != nil {
		return "", errors.New("cannot read cached plugin HEAD")
	}
	revision := cachedPluginRevision(p)
	// Only resolve ref names or object IDs, not arbitrary revision expressions.
	if err := plumbing.NewBranchReferenceName(revision).Validate(); err != nil {
		return "", errors.New("invalid cached plugin revision")
	}
	want, err := repo.ResolveRevision(plumbing.Revision(revision))
	if err != nil {
		return "", errors.New("cannot resolve cached plugin version")
	}
	if head.Hash() != *want || (fullObjectID.MatchString(revision) && !strings.EqualFold(revision, want.String())) {
		return "", errors.New("cached plugin commit does not match requested version")
	}
	return want.String(), nil
}

func (e *Executor) validatePluginCache(ctx context.Context, p *plugin.Plugin, directory string) (string, error) {
	origin, err := e.shell.Command("git", "--git-dir", filepath.Join(directory, ".git"), "--work-tree", directory, "config", "--get", "remote.origin.url").RunAndCaptureStdout(ctx)
	if err != nil {
		return "", fmt.Errorf("reading cached plugin origin: %w", err)
	}
	if err := validatePluginOrigin(p, origin); err != nil {
		return "", err
	}
	revision := cachedPluginRevision(p)
	wantCommit, err := gitRevParseInWorkingDirectory(ctx, e.shell, directory, "--verify", "--end-of-options", revision+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolving cached plugin version: %w", err)
	}
	headCommit, err := gitRevParseInWorkingDirectory(ctx, e.shell, directory, "--verify", "HEAD^{commit}")
	if err != nil {
		return "", fmt.Errorf("reading cached plugin commit: %w", err)
	}
	if strings.TrimSpace(headCommit) != strings.TrimSpace(wantCommit) {
		return "", errors.New("cached plugin commit does not match requested version")
	}
	return strings.TrimSpace(headCommit), nil
}

var fullObjectID = regexp.MustCompile(`^(?i:[0-9a-f]{40}|[0-9a-f]{64})$`)

// pluginCheckoutRevision returns the revision to pass to git checkout for a
// plugin version. git checkout looks up ref names before object IDs, so a full
// commit SHA is peeled with ^{commit} to make sure it means the commit.
func pluginCheckoutRevision(version string) string {
	if fullObjectID.MatchString(version) {
		return version + "^{commit}"
	}
	return version
}
