package main

import (
	"maps"
	"slices"

	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/host/automation"
	"github.com/wentf9/kakera/internal/host/config"
)

func buildRelocateConfigDTO(r *config.RelocateConfig) api.RelocateConfigDTO {
	red := r.Redacted()
	return api.RelocateConfigDTO{
		Enabled:              red.Enabled,
		PollInterval:         red.PollInterval.String(),
		EventDebounce:        red.EventDebounce.String(),
		SettleDelay:          red.SettleDelay.String(),
		HTTPTimeout:          red.HTTPTimeout.String(),
		MaxResponseBytes:     red.MaxResponseBytes.String(),
		HistoryRetentionDays: red.HistoryRetentionDays,
		Rules:                buildRelocateRuleDTOs(red.Rules),
	}
}

func buildRelocateRuleDTOs(rules []automation.RelocateRuleConfig) []api.RelocateRuleConfigDTO {
	out := make([]api.RelocateRuleConfigDTO, len(rules))
	for i := range rules {
		r := &rules[i]
		dto := api.RelocateRuleConfigDTO{
			ID:       r.ID,
			Enabled:  r.Enabled,
			Match:    buildRelocateMatchDTO(&r.Match),
			Locators: buildRelocateLocatorDTOs(r.Locators),
			Action: api.RelocateActionConfigDTO{
				AutoResume: r.Action.AutoResume,
				Resume:     r.Action.Resume,
				DryRun:     r.Action.DryRun,
			},
		}
		if r.SourceCheck.IsValid() {
			dto.SourceCheck = r.SourceCheck.String()
		}
		if r.VerifyMode.IsValid() {
			dto.VerifyMode = r.VerifyMode.String()
		}
		if r.SettleDelay != nil {
			dto.SettleDelay = r.SettleDelay.String()
		}
		out[i] = dto
	}
	return out
}

func buildRelocateMatchDTO(m *automation.RelocateMatchConfig) api.RelocateMatchConfigDTO {
	var protos []string
	if len(m.Protocols) > 0 {
		protos = make([]string, len(m.Protocols))
		for i, p := range m.Protocols {
			protos[i] = p.String()
		}
	}
	var states []string
	if len(m.States) > 0 {
		states = make([]string, len(m.States))
		for i, s := range m.States {
			states[i] = s.String()
		}
	}
	return api.RelocateMatchConfigDTO{
		SourcePrefixes: slices.Clone(m.SourcePrefixes),
		Protocols:      protos,
		States:         states,
		Categories:     slices.Clone(m.Categories),
		Tags:           slices.Clone(m.Tags),
	}
}

func buildRelocateLocatorDTOs(locs []automation.RelocateLocatorConfig) []api.RelocateLocatorConfigDTO {
	out := make([]api.RelocateLocatorConfigDTO, len(locs))
	for i := range locs {
		loc := &locs[i]
		dto := api.RelocateLocatorConfigDTO{
			Type:               loc.Type.String(),
			FromPrefix:         loc.FromPrefix,
			ToPrefix:           loc.ToPrefix,
			MatchRegex:         loc.MatchRegex,
			Replace:            loc.Replace,
			Dirs:               slices.Clone(loc.Dirs),
			Method:             loc.Method,
			URL:                loc.URL,
			Query:              maps.Clone(loc.Query),
			QueryEnv:           maps.Clone(loc.QueryEnv),
			Headers:            maps.Clone(loc.Headers),
			HeaderEnv:          maps.Clone(loc.HeaderEnv),
			BodyJSON:           loc.BodyJSON,
			MaxResponseBytes:   loc.MaxResponseBytes,
			MaxRequestsPerPass: loc.MaxRequestsPerPass,
			AllowRedirects:     loc.AllowRedirects,
			Path:               loc.Path,
			MaxBytes:           loc.MaxBytes,
			MaxLines:           loc.MaxLines,
			ExtractSpec:        buildRelocateExtractSpecDTO(loc.ExtractSpec),
			PathMaps:           buildRelocatePathMapDTOs(loc.PathMaps),
			AllowedRoots:       slices.Clone(loc.AllowedRoots),
			StripFileSuffixes:  loc.StripFileSuffixes,
			Roots:              slices.Clone(loc.Roots),
			MaxDepth:           loc.MaxDepth,
			IgnoreDirs:         slices.Clone(loc.IgnoreDirs),
		}
		if loc.Scope.IsValid() {
			dto.Scope = loc.Scope.String()
		}
		if loc.Timeout != nil {
			dto.Timeout = loc.Timeout.String()
		}
		if loc.Format.IsValid() {
			dto.Format = loc.Format.String()
		}
		out[i] = dto
	}
	return out
}

func buildRelocateExtractSpecDTO(spec *automation.RelocateJSONExtractSpec) *api.RelocateJSONExtractSpecDTO {
	if spec == nil {
		return nil
	}
	extract := make([]api.RelocateJSONExtractEntryDTO, len(spec.Extract))
	for i, e := range spec.Extract {
		extract[i] = api.RelocateJSONExtractEntryDTO{
			Path:            e.Path,
			Regex:           e.Regex,
			Template:        e.Template,
			SubpathTemplate: e.SubpathTemplate,
			EmitBaseAlso:    e.EmitBaseAlso,
		}
	}
	return &api.RelocateJSONExtractSpecDTO{
		OKPath:         spec.OKPath,
		OKEquals:       spec.OKEquals,
		ItemsPath:      spec.ItemsPath,
		SkipIfNonEmpty: slices.Clone(spec.SkipIfNonEmpty),
		RequireEquals:  maps.Clone(spec.RequireEquals),
		IgnoreCase:     spec.IgnoreCase,
		Extract:        extract,
	}
}

func buildRelocatePathMapDTOs(mapsIn []automation.RelocatePathMap) []api.RelocatePathMapDTO {
	if len(mapsIn) == 0 {
		return nil
	}
	out := make([]api.RelocatePathMapDTO, len(mapsIn))
	for i, m := range mapsIn {
		out[i] = api.RelocatePathMapDTO{From: m.From, To: m.To}
	}
	return out
}
