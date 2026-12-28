package cli

import (
	"context"
	"encoding/json/jsontext"
	"flag"
	"fmt"
	"io"
	"net/http"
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
)

func (a ConfigActionKind) IsValid() bool {
	switch a {
	case ConfigActionGet,
		ConfigActionSet,
		ConfigActionReset,
		ConfigActionReload:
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
	Patch     map[string]jsontext.Value `json:"patch"`
	Temporary bool                      `json:"temporary,omitzero"`
}

type ResetConfigRequest struct {
	Keys  []string `json:"keys"`
	Scope string   `json:"scope,omitempty"`
}

type ReloadConfigRequest struct {
	Force bool `json:"force,omitzero"`
}

type ReloadResultDTO struct {
	Reloaded          bool     `json:"reloaded"`
	Unchanged         bool     `json:"unchanged"`
	Applied           []string `json:"applied"`
	DeferredUntilIdle []string `json:"deferred_until_idle"`
	RequiresRestart   []string `json:"requires_restart"`
}

type ConfigFieldSchemaDTO struct {
	Key                  string         `json:"key"`
	Section              string         `json:"section"`
	Tier                 string         `json:"tier"`
	ValueKind            string         `json:"value_kind"`
	Default              jsontext.Value `json:"default,omitzero"`
	EnvVar               string         `json:"env_var,omitempty"`
	ReadOnly             bool           `json:"read_only,omitzero"`
	StartupOnly          bool           `json:"startup_only,omitzero"`
	Privileged           bool           `json:"privileged,omitzero"`
	DeferredWhenBTActive bool           `json:"deferred_when_bt_active,omitzero"`
	HasSecret            bool           `json:"has_secret,omitzero"`
	SecretKind           string         `json:"secret_kind,omitempty"`
	EnumValues           []string       `json:"enum_values,omitempty"`
}

type ConfigSchemaDTO struct {
	Version  int                    `json:"version"`
	Sections []string               `json:"sections"`
	Fields   []ConfigFieldSchemaDTO `json:"fields"`
}

type RuntimeConfigSnapshotDTO struct {
	Values           map[string]any    `json:"values"`
	Sources          map[string]string `json:"sources"`
	Schema           ConfigSchemaDTO   `json:"schema"`
	DBOverrides      []string          `json:"db_overrides"`
	RuntimeOverrides []string          `json:"runtime_overrides"`
	PendingFields    []string          `json:"pending_fields"`
	BoundAddr        string            `json:"bound_addr"`
	ConfigFile       string            `json:"config_file"`
	HasSecret        bool              `json:"has_secret"`
}

type RuntimeConfigMutationDTO struct {
	Result   ReloadResultDTO          `json:"result"`
	Snapshot RuntimeConfigSnapshotDTO `json:"snapshot"`
}

type ConfigFlags struct {
	Client        ClientFlags
	Action        ConfigActionKind
	Keys          []string
	OverridesOnly bool
	Temporary     bool
	RawJSON       bool
	Force         bool
	ResetScope    ConfigResetScope
	Patch         map[string]jsontext.Value
}

func (c *APIClient) GetConfig(ctx context.Context) (RuntimeConfigSnapshotDTO, error) {
	var out RuntimeConfigSnapshotDTO
	if err := c.doJSON(ctx, http.MethodGet, "/kakera/api/v1/config", nil, nil, &out); err != nil {
		return RuntimeConfigSnapshotDTO{}, err
	}
	return out, nil
}

func (c *APIClient) PatchConfig(ctx context.Context, req PatchConfigRequest) (RuntimeConfigMutationDTO, error) {
	if len(req.Patch) == 0 {
		return RuntimeConfigMutationDTO{}, fmt.Errorf("%w: config patch must not be empty", ErrInvalidArgs)
	}
	var out RuntimeConfigMutationDTO
	if err := c.doJSON(ctx, http.MethodPatch, "/kakera/api/v1/config", nil, req, &out); err != nil {
		return RuntimeConfigMutationDTO{}, err
	}
	return out, nil
}

func (c *APIClient) ResetConfig(ctx context.Context, req ResetConfigRequest) (RuntimeConfigMutationDTO, error) {
	if len(req.Keys) == 0 {
		return RuntimeConfigMutationDTO{}, fmt.Errorf("%w: reset requires at least one key or pattern", ErrInvalidArgs)
	}
	var out RuntimeConfigMutationDTO
	if err := c.doJSON(ctx, http.MethodPost, "/kakera/api/v1/config/reset", nil, req, &out); err != nil {
		return RuntimeConfigMutationDTO{}, err
	}
	return out, nil
}

func (c *APIClient) ReloadConfig(ctx context.Context, force bool) (ReloadResultDTO, error) {
	var out ReloadResultDTO
	if err := c.doJSON(ctx, http.MethodPost, "/kakera/api/v1/config/reload", nil, ReloadConfigRequest{Force: force}, &out); err != nil {
		return ReloadResultDTO{}, err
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
	default:
		if strings.HasPrefix(args[0], "-") || matchesAnyKnownRuntimeConfigFilter(args[0]) {
			return parseConfigGetArgs(args)
		}
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf(
			"%w: unknown config action or key %q (expected get, set, reset, reload, or a config key/section)",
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
	patch := make(map[string]jsontext.Value, len(pairs))
	for _, pair := range pairs {
		if applyErr := applyRuntimeConfigPatchEntry(patch, pair.key, pair.val, flags.RawJSON); applyErr != nil {
			return ParsedCommand{Kind: CommandInvalid}, applyErr
		}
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
