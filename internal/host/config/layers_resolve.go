package config

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/ports"
)

func ResolveLayers(stack LayerStack) (ResolvedConfig, error) {
	cfg := DefaultConfig()
	specs := AllFieldSpecs()
	sources := make(map[string]LayerSource, len(specs))
	for _, spec := range specs {
		sources[spec.Key] = SourceDefault
	}

	yamlDL := stack.YAMLDownload.Clone()
	if err := yamlDL.ValidateGlobalScope(); err != nil {
		return ResolvedConfig{}, fmt.Errorf("%w: yaml download layer: %w", ErrInvalidConfig, err)
	}
	if err := applySparseLayer(cfg, stack.YAML, SourceYAML, sources); err != nil {
		return ResolvedConfig{}, err
	}
	if err := applyYAMLDownloadPostProcess(cfg, stack.YAML, &yamlDL, sources); err != nil {
		return ResolvedConfig{}, err
	}
	if err := applySparseLayer(cfg, stack.DB, SourceDB, sources); err != nil {
		return ResolvedConfig{}, err
	}

	envDL := stack.EnvDownload.Clone()
	if err := applySparseLayer(cfg, stack.Env, SourceEnv, sources); err != nil {
		return ResolvedConfig{}, err
	}
	if err := applyEnvProxyPostProcess(cfg, stack.Env, &envDL, yamlDL, sources); err != nil {
		return ResolvedConfig{}, err
	}
	if err := applySparseLayer(cfg, stack.CLI, SourceCLI, sources); err != nil {
		return ResolvedConfig{}, err
	}
	if err := applySparseLayer(cfg, stack.Runtime, SourceRuntime, sources); err != nil {
		return ResolvedConfig{}, err
	}

	cfg.YAMLLayer = yamlDL
	cfg.EnvCLILayer = mergeOptionLayer(envDL, stack.CLIDownload)
	if err := cfg.Validate(); err != nil {
		return ResolvedConfig{}, err
	}
	return ResolvedConfig{
		Config:       cfg,
		Sources:      sources,
		YAMLDownload: yamlDL.Clone(),
	}, nil
}

func applyYAMLDownloadPostProcess(
	cfg *Config,
	yamlLayer SparseLayer,
	yamlDL *option.GlobalOptionLayer,
	sources map[string]LayerSource,
) error {
	hasYAMLProxy := cfg.Proxy.Target.Kind != ports.ProxyKindDirect || len(cfg.Proxy.Rules) > 0
	wasDirect := cfg.Proxy.Target.Kind == ports.ProxyKindDirect
	if err := reconcileYAMLDownloadProxy(cfg, yamlDL, hasYAMLProxy); err != nil {
		return err
	}
	if wasDirect && cfg.Proxy.Target.Kind != ports.ProxyKindDirect {
		sources["proxy.all_proxy"] = SourceYAML
	}
	if !yamlLayer.Has("storage.dir") {
		if d, ok := yamlDL.Dir.Get(); ok && d != "" {
			cfg.Storage.Dir = d
			sources["storage.dir"] = SourceYAML
		}
	}
	if !yamlLayer.Has("storage.temp_dir") {
		if td, ok := yamlDL.TempDir.Get(); ok && td != "" {
			cfg.Storage.TempDir = td
			sources["storage.temp_dir"] = SourceYAML
		}
	}
	return nil
}

func applyEnvProxyPostProcess(
	cfg *Config,
	envLayer SparseLayer,
	envDL *option.GlobalOptionLayer,
	yamlDL option.GlobalOptionLayer,
	sources map[string]LayerSource,
) error {
	if envLayer.Has("proxy.all_proxy") {
		envDL.AllProxy = algebraic.Some("")
		return nil
	}
	if !envLayer.Has("proxy.no_proxy") || len(cfg.Proxy.NoProxy) == 0 || cfg.Proxy.Target.Kind != ports.ProxyKindDirect {
		return nil
	}
	yamlProxy, hasYAML := yamlDL.AllProxy.Get()
	if !hasYAML || yamlProxy == "" {
		return nil
	}
	target, err := parseCredentialFreeDownloadProxy(yamlProxy)
	if err != nil {
		return err
	}
	cfg.Proxy.Target = target
	sources["proxy.all_proxy"] = SourceYAML
	envDL.AllProxy = algebraic.Some("")
	return nil
}

func applySparseLayer(cfg *Config, layer SparseLayer, src LayerSource, sources map[string]LayerSource) error {
	if layer.Len() == 0 {
		return nil
	}
	for _, key := range layer.Keys() {
		spec, ok := LookupFieldSpec(key)
		if !ok {
			return fmt.Errorf("%w: unknown config key %q", ErrInvalidConfig, redact.Text(key))
		}
		if src == SourceDB && spec.Tier != FieldTier2App {
			return fmt.Errorf("%w: %s layer cannot set %s key %q", ErrInvalidConfig, src, spec.Tier, key)
		}
		if key == "server.cors_allow_origin" || key == "server.allow_origin_all" {
			continue
		}
		raw, _ := layer.Get(key)
		if err := applySparseKey(cfg, layer, src, sources, spec, raw); err != nil {
			return err
		}
		sources[key] = src
	}
	return applyLayeredCORS(&cfg.Server, layer, src, sources)
}

func applyLayeredCORS(dst *ServerConfig, layer SparseLayer, src LayerSource, sources map[string]LayerSource) error {
	hasOrigin := layer.Has("server.cors_allow_origin")
	hasAllowAll := layer.Has("server.allow_origin_all")
	if !hasOrigin && !hasAllowAll {
		return nil
	}
	origin, allowAll, err := decodeLayeredCORS(layer, hasOrigin, hasAllowAll)
	if err != nil {
		return err
	}
	switch {
	case hasOrigin && hasAllowAll:
		if err := applyCORSConfig(dst, &origin, &allowAll); err != nil {
			return err
		}
		sources["server.cors_allow_origin"] = src
		sources["server.allow_origin_all"] = src
	case hasOrigin:
		val := strings.TrimSpace(origin)
		dst.CORSAllowOrigin = val
		dst.AllowOriginAll = val == "*"
		sources["server.cors_allow_origin"] = src
		sources["server.allow_origin_all"] = src
	case hasAllowAll:
		dst.AllowOriginAll = allowAll
		sources["server.allow_origin_all"] = src
		if allowAll {
			dst.CORSAllowOrigin = "*"
			sources["server.cors_allow_origin"] = src
		} else if dst.CORSAllowOrigin == "*" {
			dst.CORSAllowOrigin = ""
			sources["server.cors_allow_origin"] = src
		}
	}
	return nil
}

func decodeLayeredCORS(layer SparseLayer, hasOrigin, hasAllowAll bool) (string, bool, error) {
	var origin string
	if hasOrigin {
		raw, _ := layer.Get("server.cors_allow_origin")
		if err := decodeSparseJSON(raw, "server.cors_allow_origin", false, &origin); err != nil {
			return "", false, err
		}
		if strings.ContainsAny(origin, "\x00\r\n") {
			return "", false, fmt.Errorf("%w: server.cors_allow_origin must not contain control characters", ErrInvalidConfig)
		}
	}
	var allowAll bool
	if hasAllowAll {
		raw, _ := layer.Get("server.allow_origin_all")
		if err := decodeSparseJSON(raw, "server.allow_origin_all", false, &allowAll); err != nil {
			return "", false, err
		}
	}
	return origin, allowAll, nil
}

func decodeSparseJSON[T any](raw jsontext.Value, key string, hasSecret bool, dst *T) error {
	if err := jsonv2.Unmarshal(raw, dst, jsonv2.RejectUnknownMembers(true)); err != nil {
		if hasSecret {
			return fmt.Errorf("%w: %s: invalid value", ErrInvalidConfig, key)
		}
		return fmt.Errorf("%w: %s: %s", ErrInvalidConfig, key, redact.Text(err.Error()))
	}
	return nil
}

func decodeTrimmedNoCtrl(raw jsontext.Value, key string, dst *string) error {
	var s string
	if err := decodeSparseJSON(raw, key, false, &s); err != nil {
		return err
	}
	if strings.ContainsAny(s, "\x00\r\n") {
		return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, key)
	}
	*dst = strings.TrimSpace(s)
	return nil
}

func decodeLowerTrimmed(raw jsontext.Value, key string, dst *string) error {
	var s string
	if err := decodeSparseJSON(raw, key, false, &s); err != nil {
		return err
	}
	*dst = strings.ToLower(strings.TrimSpace(s))
	return nil
}

func decodeByteSize(raw jsontext.Value, key string, dst *option.ByteSize) error {
	var s string
	if err := decodeSparseJSON(raw, key, false, &s); err != nil {
		return err
	}
	sz, err := option.ParseByteSize(strings.TrimSpace(s))
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrInvalidConfig, key, err)
	}
	*dst = sz
	return nil
}

func decodeSecretBox(raw jsontext.Value, key string, dst *secret.Box) error {
	var s string
	if err := decodeSparseJSON(raw, key, true, &s); err != nil {
		return err
	}
	if strings.ContainsAny(s, "\x00\r\n") {
		return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, key)
	}
	if s == "" {
		*dst = secret.None()
		return nil
	}
	*dst = secret.New(s)
	return nil
}

func decodeBTString(raw jsontext.Value, key string, trim bool, dst *string) error {
	var s string
	if err := decodeSparseJSON(raw, key, false, &s); err != nil {
		return err
	}
	if s == "" {
		*dst = ""
		return nil
	}
	if strings.ContainsAny(s, "\x00\r\n") {
		return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, key)
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return fmt.Errorf("%w: %s must not be whitespace-only", ErrInvalidConfig, key)
	}
	if trim {
		*dst = trimmed
	} else {
		*dst = s
	}
	return nil
}

func decodeStringSlice(raw jsontext.Value, key string, dst *[]string) error {
	var s []string
	if err := decodeSparseJSON(raw, key, false, &s); err != nil {
		return err
	}
	if len(s) == 0 {
		*dst = nil
		return nil
	}
	*dst = slices.Clone(s)
	return nil
}

func decodeFiniteFloat64(raw jsontext.Value, key string, dst *float64) error {
	var v float64
	if err := decodeSparseJSON(raw, key, false, &v); err != nil {
		return err
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return fmt.Errorf("%w: %s must be finite", ErrInvalidConfig, key)
	}
	*dst = v
	return nil
}

func mergeOptionLayer(base, patch option.GlobalOptionLayer) option.GlobalOptionLayer {
	out := base.Clone()
	out.Dir = patch.Dir.Or(out.Dir)
	out.Out = patch.Out.Or(out.Out)
	out.TempDir = patch.TempDir.Or(out.TempDir)
	out.MaxConnectionPerServer = patch.MaxConnectionPerServer.Or(out.MaxConnectionPerServer)
	out.Split = patch.Split.Or(out.Split)
	out.MinSplitSize = patch.MinSplitSize.Or(out.MinSplitSize)
	out.MaxDownloadLimit = patch.MaxDownloadLimit.Or(out.MaxDownloadLimit)
	out.MaxOverallDownloadLimit = patch.MaxOverallDownloadLimit.Or(out.MaxOverallDownloadLimit)
	out.MaxUploadLimit = patch.MaxUploadLimit.Or(out.MaxUploadLimit)
	out.MaxOverallUploadLimit = patch.MaxOverallUploadLimit.Or(out.MaxOverallUploadLimit)
	out.MaxConcurrentDownloads = patch.MaxConcurrentDownloads.Or(out.MaxConcurrentDownloads)
	if h, ok := patch.Header.Get(); ok {
		out.Header = algebraic.Some(slices.Clone(h))
	}
	out.AllProxy = patch.AllProxy.Or(out.AllProxy)
	out.UserAgent = patch.UserAgent.Or(out.UserAgent)
	out.Referer = patch.Referer.Or(out.Referer)
	out.Checksum = patch.Checksum.Or(out.Checksum)
	out.SelectFile = patch.SelectFile.Or(out.SelectFile)
	out.SeedRatio = patch.SeedRatio.Or(out.SeedRatio)
	out.SeedTime = patch.SeedTime.Or(out.SeedTime)
	out.MaxTries = patch.MaxTries.Or(out.MaxTries)
	out.RetryWait = patch.RetryWait.Or(out.RetryWait)
	out.Timeout = patch.Timeout.Or(out.Timeout)
	out.ConnectTimeout = patch.ConnectTimeout.Or(out.ConnectTimeout)
	out.LowestSpeedLimit = patch.LowestSpeedLimit.Or(out.LowestSpeedLimit)
	out.AutoFileRenaming = patch.AutoFileRenaming.Or(out.AutoFileRenaming)
	out.AllowOverwrite = patch.AllowOverwrite.Or(out.AllowOverwrite)
	out.Continue = patch.Continue.Or(out.Continue)
	out.CheckCertificate = patch.CheckCertificate.Or(out.CheckCertificate)
	out.SequentialDownload = patch.SequentialDownload.Or(out.SequentialDownload)
	if len(patch.LegacyPassthrough) > 0 {
		if out.LegacyPassthrough == nil {
			out.LegacyPassthrough = make(map[string]string, len(patch.LegacyPassthrough))
		}
		maps.Copy(out.LegacyPassthrough, patch.LegacyPassthrough)
	}
	return out
}
