package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/wentf9/kakera/internal/termstyle"
)

//kakera:failclosed
type ConfigActionKind uint8

const (
	ConfigActionInvalid ConfigActionKind = iota
	ConfigActionGet
	ConfigActionSet
	ConfigActionReset
	ConfigActionReload
	ConfigActionOptions
)

func (a ConfigActionKind) IsValid() bool {
	switch a {
	case ConfigActionGet,
		ConfigActionSet,
		ConfigActionReset,
		ConfigActionReload,
		ConfigActionOptions:
		return true
	default:
		return false
	}
}

func (a ConfigActionKind) String() string {
	switch a {
	case ConfigActionGet:
		return "get"
	case ConfigActionSet:
		return "set"
	case ConfigActionReset:
		return "reset"
	case ConfigActionReload:
		return "reload"
	case ConfigActionOptions:
		return "options"
	default:
		return "invalid"
	}
}

//kakera:failclosed
type ConfigOptionsActionKind uint8

const (
	ConfigOptionsActionInvalid ConfigOptionsActionKind = iota
	ConfigOptionsActionGet
	ConfigOptionsActionSet
)

func (a ConfigOptionsActionKind) IsValid() bool {
	switch a {
	case ConfigOptionsActionGet, ConfigOptionsActionSet:
		return true
	default:
		return false
	}
}

func (a ConfigOptionsActionKind) String() string {
	switch a {
	case ConfigOptionsActionGet:
		return "get"
	case ConfigOptionsActionSet:
		return "set"
	default:
		return "invalid"
	}
}

//kakera:failclosed
type ConfigResetScope uint8

const (
	ConfigResetScopeInvalid ConfigResetScope = iota
	ConfigResetScopeAll
	ConfigResetScopeDB
	ConfigResetScopeRuntime
)

func (s ConfigResetScope) IsValid() bool {
	switch s {
	case ConfigResetScopeAll, ConfigResetScopeDB, ConfigResetScopeRuntime:
		return true
	default:
		return false
	}
}

func (s ConfigResetScope) String() string {
	switch s {
	case ConfigResetScopeAll:
		return "all"
	case ConfigResetScopeDB:
		return "db"
	case ConfigResetScopeRuntime:
		return "runtime"
	default:
		return "invalid"
	}
}

func ParseConfigResetScope(raw string) (ConfigResetScope, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "all":
		return ConfigResetScopeAll, nil
	case "db":
		return ConfigResetScopeDB, nil
	case "runtime":
		return ConfigResetScopeRuntime, nil
	default:
		return ConfigResetScopeInvalid, fmt.Errorf("invalid reset scope %q (expected all, db, or runtime)", redactFlagError(raw))
	}
}

type PatchConfigRequest struct {
	Patch     map[string]json.RawMessage `json:"patch"`
	Temporary bool                       `json:"temporary,omitempty"`
}

type ResetConfigRequest struct {
	Keys  []string `json:"keys"`
	Scope string   `json:"scope,omitempty"`
}

type ReloadConfigRequest struct {
	Force bool `json:"force,omitempty"`
}

type ReloadResultDTO struct {
	Reloaded          bool     `json:"reloaded"`
	Unchanged         bool     `json:"unchanged"`
	Applied           []string `json:"applied"`
	DeferredUntilIdle []string `json:"deferred_until_idle"`
	RequiresRestart   []string `json:"requires_restart"`
}

type RuntimeConfigSnapshotDTO struct {
	Config           map[string]any    `json:"config"`
	Sources          map[string]string `json:"sources"`
	DBOverrides      []string          `json:"db_overrides"`
	RuntimeOverrides []string          `json:"runtime_overrides"`
	PendingFields    []string          `json:"pending_fields"`
	BoundAddr        string            `json:"bound_addr"`
	ConfigFile       string            `json:"config_file"`
	HasRPCSecret     bool              `json:"has_rpc_secret"`
	Tier1Fields      []string          `json:"tier1_fields"`
	ReadOnlyFields   []string          `json:"read_only_fields"`
	PrivilegedFields []string          `json:"privileged_fields"`
}

type RuntimeConfigMutationDTO struct {
	Result   ReloadResultDTO          `json:"result"`
	Snapshot RuntimeConfigSnapshotDTO `json:"snapshot"`
}

type ConfigFlags struct {
	Client        ClientFlags
	Action        ConfigActionKind
	OptionsAction ConfigOptionsActionKind
	Keys          []string
	OverridesOnly bool
	Temporary     bool
	RawJSON       bool
	Force         bool
	ResetScope    ConfigResetScope
	Patch         map[string]json.RawMessage
	OptionPatch   map[string]any
}

func (c *APIClient) GetConfig(ctx context.Context) (RuntimeConfigSnapshotDTO, error) {
	var out RuntimeConfigSnapshotDTO
	if err := c.doJSON(ctx, http.MethodGet, "/api/v2/config", nil, nil, &out); err != nil {
		return RuntimeConfigSnapshotDTO{}, err
	}
	return out, nil
}

func (c *APIClient) PatchConfig(ctx context.Context, req PatchConfigRequest) (RuntimeConfigMutationDTO, error) {
	if len(req.Patch) == 0 {
		return RuntimeConfigMutationDTO{}, fmt.Errorf("%w: config patch must not be empty", ErrInvalidArgs)
	}
	var out RuntimeConfigMutationDTO
	if err := c.doJSON(ctx, http.MethodPatch, "/api/v2/config", nil, req, &out); err != nil {
		return RuntimeConfigMutationDTO{}, err
	}
	return out, nil
}

func (c *APIClient) ResetConfig(ctx context.Context, req ResetConfigRequest) (RuntimeConfigMutationDTO, error) {
	if len(req.Keys) == 0 {
		return RuntimeConfigMutationDTO{}, fmt.Errorf("%w: reset requires at least one key or pattern", ErrInvalidArgs)
	}
	var out RuntimeConfigMutationDTO
	if err := c.doJSON(ctx, http.MethodPost, "/api/v2/config/reset", nil, req, &out); err != nil {
		return RuntimeConfigMutationDTO{}, err
	}
	return out, nil
}

func (c *APIClient) ReloadConfig(ctx context.Context, force bool) (ReloadResultDTO, error) {
	var out ReloadResultDTO
	if err := c.doJSON(ctx, http.MethodPost, "/api/v2/config/reload", nil, ReloadConfigRequest{Force: force}, &out); err != nil {
		return ReloadResultDTO{}, err
	}
	return out, nil
}

func (c *APIClient) GetGlobalOptions(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	if err := c.doJSON(ctx, http.MethodGet, "/api/v2/options", nil, nil, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = make(map[string]any)
	}
	return out, nil
}

func (c *APIClient) PatchGlobalOptions(ctx context.Context, patch map[string]any) (map[string]any, error) {
	if len(patch) == 0 {
		return nil, fmt.Errorf("%w: global options patch must not be empty", ErrInvalidArgs)
	}
	var out map[string]any
	if err := c.doJSON(ctx, http.MethodPatch, "/api/v2/options", nil, patch, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = make(map[string]any)
	}
	return out, nil
}

func parseConfigArgs(args []string) (ParsedCommand, error) {
	if len(args) == 0 {
		return parseConfigGetArgs(nil)
	}
	if isHelpFlag(args[0]) {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "config"}, nil
	}
	switch args[0] {
	case "get":
		return parseConfigGetArgs(args[1:])
	case "set":
		return parseConfigSetArgs(args[1:])
	case "reset":
		return parseConfigResetArgs(args[1:])
	case "reload":
		return parseConfigReloadArgs(args[1:])
	case "options":
		return parseConfigOptionsArgs(args[1:])
	default:
		if strings.HasPrefix(args[0], "-") || matchesAnyKnownRuntimeConfigFilter(args[0]) {
			return parseConfigGetArgs(args)
		}
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf(
			"%w: unknown config action or key %q (expected get, set, reset, reload, options, or a config key/section)",
			ErrInvalidArgs,
			redactConfigArgError(args[0]),
		)
	}
}

func parseConfigGetArgs(args []string) (ParsedCommand, error) {
	flags := ConfigFlags{Action: ConfigActionGet}
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("config get", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &flags.Client, &deferred)
	fs.BoolVar(&flags.OverridesOnly, "overrides-only", false, "show only non-default or overridden keys")

	posArgs, helpRequested, err := parseClientFlagSet(fs, args, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "config"}, nil
	}
	keys, err := validateConfigFilterArgs("config get", posArgs)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	flags.Keys = keys
	return ParsedCommand{Kind: CommandConfig, Config: flags}, nil
}

func parseConfigSetArgs(args []string) (ParsedCommand, error) {
	flags := ConfigFlags{Action: ConfigActionSet}
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("config set", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &flags.Client, &deferred)
	fs.BoolVar(&flags.Temporary, "temporary", false, "apply changes only in memory without persisting to SQLite")
	fs.BoolVar(&flags.RawJSON, "raw-json", false, "interpret values as raw JSON literals")

	posArgs, helpRequested, err := parseClientFlagSet(fs, args, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "config"}, nil
	}
	pairs, err := parseConfigAssignmentPairs("config set", posArgs)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	patch := make(map[string]json.RawMessage, len(pairs))
	for _, pair := range pairs {
		encoded, encErr := encodeRuntimeConfigPatchValue(pair.key, pair.val, flags.RawJSON)
		if encErr != nil {
			return ParsedCommand{Kind: CommandInvalid}, encErr
		}
		patch[strings.TrimSpace(pair.key)] = encoded
	}
	flags.Patch = patch
	return ParsedCommand{Kind: CommandConfig, Config: flags}, nil
}

func parseConfigResetArgs(args []string) (ParsedCommand, error) {
	flags := ConfigFlags{
		Action:     ConfigActionReset,
		ResetScope: ConfigResetScopeAll,
	}
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("config reset", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &flags.Client, &deferred)
	fs.Var(&resetScopeFlagValue{dst: &flags.ResetScope}, "scope", "reset layer scope: all, db, runtime")

	posArgs, helpRequested, err := parseClientFlagSet(fs, args, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "config"}, nil
	}
	keys, err := validateConfigFilterArgs("config reset", posArgs)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if len(keys) == 0 {
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf("%w: config reset requires at least one <key-or-pattern>", ErrInvalidArgs)
	}
	flags.Keys = keys
	return ParsedCommand{Kind: CommandConfig, Config: flags}, nil
}

func parseConfigReloadArgs(args []string) (ParsedCommand, error) {
	flags := ConfigFlags{Action: ConfigActionReload}
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("config reload", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &flags.Client, &deferred)
	fs.BoolVar(&flags.Force, "force", false, "clear ephemeral runtime overrides before reloading YAML")
	fs.BoolVar(&flags.Force, "f", false, "shorthand for --force")

	posArgs, helpRequested, err := parseClientFlagSet(fs, args, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "config"}, nil
	}
	if len(posArgs) > 0 {
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf(
			"%w: unexpected positional argument %q for config reload",
			ErrInvalidArgs,
			redactConfigArgError(posArgs[0]),
		)
	}
	return ParsedCommand{Kind: CommandConfig, Config: flags}, nil
}

func parseConfigOptionsArgs(args []string) (ParsedCommand, error) {
	if len(args) == 0 {
		return parseConfigOptionsGetArgs(nil)
	}
	if isHelpFlag(args[0]) {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "config"}, nil
	}
	switch args[0] {
	case "get":
		return parseConfigOptionsGetArgs(args[1:])
	case "set":
		return parseConfigOptionsSetArgs(args[1:])
	default:
		return parseConfigOptionsGetArgs(args)
	}
}

func parseConfigOptionsGetArgs(args []string) (ParsedCommand, error) {
	flags := ConfigFlags{
		Action:        ConfigActionOptions,
		OptionsAction: ConfigOptionsActionGet,
	}
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("config options get", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &flags.Client, &deferred)

	posArgs, helpRequested, err := parseClientFlagSet(fs, args, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "config"}, nil
	}
	keys, err := validateConfigFilterArgs("config options get", posArgs)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	for _, k := range keys {
		if strings.ContainsRune(k, '=') {
			return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf(
				"%w: unexpected assignment %q for config options get (use \"kakera config options set\" to modify options)",
				ErrInvalidArgs,
				redactConfigArgError(k),
			)
		}
	}
	flags.Keys = keys
	return ParsedCommand{Kind: CommandConfig, Config: flags}, nil
}

func parseConfigOptionsSetArgs(args []string) (ParsedCommand, error) {
	flags := ConfigFlags{
		Action:        ConfigActionOptions,
		OptionsAction: ConfigOptionsActionSet,
	}
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("config options set", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &flags.Client, &deferred)
	fs.BoolVar(&flags.RawJSON, "raw-json", false, "interpret values as raw JSON literals")

	posArgs, helpRequested, err := parseClientFlagSet(fs, args, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "config"}, nil
	}
	pairs, err := parseConfigAssignmentPairs("config options set", posArgs)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	patch := make(map[string]any, len(pairs))
	for _, pair := range pairs {
		if applyErr := applyGlobalOptionPatchEntry(patch, pair.key, pair.val, flags.RawJSON); applyErr != nil {
			return ParsedCommand{Kind: CommandInvalid}, applyErr
		}
	}
	flags.OptionPatch = patch
	return ParsedCommand{Kind: CommandConfig, Config: flags}, nil
}

type configAssignmentPair struct {
	key string
	val string
}

func parseConfigAssignmentPairs(cmd string, posArgs []string) ([]configAssignmentPair, error) {
	if len(posArgs) == 0 {
		return nil, fmt.Errorf("%w: %s requires at least one <key=value> (or single <key> <value>)", ErrInvalidArgs, cmd)
	}
	if len(posArgs) == 2 && !strings.ContainsRune(posArgs[0], '=') {
		if strings.ContainsAny(posArgs[0], "\x00\r\n") {
			return nil, fmt.Errorf("%w: %s key must not contain control characters", ErrInvalidArgs, cmd)
		}
		key := strings.TrimSpace(posArgs[0])
		if key == "" {
			return nil, fmt.Errorf("%w: %s key must not be empty", ErrInvalidArgs, cmd)
		}
		return []configAssignmentPair{{key: key, val: posArgs[1]}}, nil
	}
	pairs := make([]configAssignmentPair, 0, len(posArgs))
	for _, raw := range posArgs {
		k, v, hasEq := strings.Cut(raw, "=")
		if !hasEq {
			return nil, fmt.Errorf("%w: %s expects <key=value> assignments (or a single <key> <value>)", ErrInvalidArgs, cmd)
		}
		if strings.ContainsAny(k, "\x00\r\n") {
			return nil, fmt.Errorf("%w: %s key must not contain control characters", ErrInvalidArgs, cmd)
		}
		key := strings.TrimSpace(k)
		if key == "" {
			return nil, fmt.Errorf("%w: %s key must not be empty", ErrInvalidArgs, cmd)
		}
		pairs = append(pairs, configAssignmentPair{key: key, val: v})
	}
	return pairs, nil
}

func validateConfigFilterArgs(cmd string, posArgs []string) ([]string, error) {
	if len(posArgs) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(posArgs))
	for _, raw := range posArgs {
		if strings.ContainsAny(raw, "\x00\r\n") {
			return nil, fmt.Errorf("%w: %s argument must not contain control characters", ErrInvalidArgs, cmd)
		}
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return nil, fmt.Errorf("%w: %s argument must not be empty", ErrInvalidArgs, cmd)
		}
		out = append(out, trimmed)
	}
	return out, nil
}

type resetScopeFlagValue struct {
	dst *ConfigResetScope
}

func (f *resetScopeFlagValue) String() string {
	if f == nil || f.dst == nil || !f.dst.IsValid() {
		return ""
	}
	return f.dst.String()
}

func (f *resetScopeFlagValue) Set(raw string) error {
	scope, err := ParseConfigResetScope(raw)
	if err != nil {
		return err
	}
	*f.dst = scope
	return nil
}

func runConfigCommand(
	ctx context.Context,
	client *APIClient,
	flags ConfigFlags,
	jsonMode bool,
	out io.Writer,
	styler termstyle.Styler,
) error {
	switch flags.Action {
	case ConfigActionGet:
		return runConfigGetCommand(ctx, client, flags, jsonMode, out, styler)
	case ConfigActionSet:
		return runConfigSetCommand(ctx, client, flags, jsonMode, out, styler)
	case ConfigActionReset:
		return runConfigResetCommand(ctx, client, flags, jsonMode, out, styler)
	case ConfigActionReload:
		return runConfigReloadCommand(ctx, client, flags, jsonMode, out, styler)
	case ConfigActionOptions:
		return runConfigOptionsCommand(ctx, client, flags, jsonMode, out, styler)
	default:
		return fmt.Errorf("%w: invalid config action %q", ErrInvalidArgs, flags.Action.String())
	}
}

func runConfigGetCommand(
	ctx context.Context,
	client *APIClient,
	flags ConfigFlags,
	jsonMode bool,
	out io.Writer,
	styler termstyle.Styler,
) error {
	snap, err := client.GetConfig(ctx)
	if err != nil {
		return err
	}
	if jsonMode {
		if len(flags.Keys) == 0 && !flags.OverridesOnly {
			return RenderJSON(out, snap)
		}
		filtered, filterErr := filterConfigSnapshotDTO(snap, flags.Keys, flags.OverridesOnly)
		if filterErr != nil {
			return filterErr
		}
		return RenderJSON(out, filtered)
	}
	return RenderConfigSnapshot(out, snap, flags.Keys, flags.OverridesOnly, styler)
}

func runConfigSetCommand(
	ctx context.Context,
	client *APIClient,
	flags ConfigFlags,
	jsonMode bool,
	out io.Writer,
	styler termstyle.Styler,
) error {
	res, err := client.PatchConfig(ctx, PatchConfigRequest{
		Patch:     flags.Patch,
		Temporary: flags.Temporary,
	})
	if err != nil {
		return err
	}
	if jsonMode {
		return RenderJSON(out, res)
	}
	return renderConfigMutationResult(out, "Updated", res.Result, styler)
}

func runConfigResetCommand(
	ctx context.Context,
	client *APIClient,
	flags ConfigFlags,
	jsonMode bool,
	out io.Writer,
	styler termstyle.Styler,
) error {
	if !flags.ResetScope.IsValid() {
		return fmt.Errorf("%w: invalid reset scope %q", ErrInvalidArgs, flags.ResetScope.String())
	}
	res, err := client.ResetConfig(ctx, ResetConfigRequest{
		Keys:  flags.Keys,
		Scope: flags.ResetScope.String(),
	})
	if err != nil {
		return err
	}
	if jsonMode {
		return RenderJSON(out, res)
	}
	return renderConfigMutationResult(out, "Reset", res.Result, styler)
}

func runConfigReloadCommand(
	ctx context.Context,
	client *APIClient,
	flags ConfigFlags,
	jsonMode bool,
	out io.Writer,
	styler termstyle.Styler,
) error {
	res, err := client.ReloadConfig(ctx, flags.Force)
	if err != nil {
		return err
	}
	if jsonMode {
		return RenderJSON(out, res)
	}
	return RenderConfigReloadResult(out, res, styler)
}

func runConfigOptionsCommand(
	ctx context.Context,
	client *APIClient,
	flags ConfigFlags,
	jsonMode bool,
	out io.Writer,
	styler termstyle.Styler,
) error {
	switch flags.OptionsAction {
	case ConfigOptionsActionGet:
		opts, err := client.GetGlobalOptions(ctx)
		if err != nil {
			return err
		}
		if jsonMode {
			filtered, filterErr := filterGlobalOptionsMap(opts, flags.Keys)
			if filterErr != nil {
				return filterErr
			}
			return RenderJSON(out, filtered)
		}
		return RenderGlobalOptions(out, opts, flags.Keys, styler)
	case ConfigOptionsActionSet:
		updated, err := client.PatchGlobalOptions(ctx, flags.OptionPatch)
		if err != nil {
			return err
		}
		if jsonMode {
			return RenderJSON(out, updated)
		}
		setKeys := slices.Sorted(maps.Keys(flags.OptionPatch))
		return renderGlobalOptionsUpdated(out, updated, setKeys, styler)
	default:
		return fmt.Errorf("%w: invalid config options action %q", ErrInvalidArgs, flags.OptionsAction.String())
	}
}
