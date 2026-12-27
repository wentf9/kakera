package config

import (
	"encoding/json/jsontext"
	"fmt"
	"math"
	"slices"
	"strconv"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/ports"
)

func populateYAMLDownload(b *yamlSparseBuilder, d *YAMLDownloadConfig) {
	addYAMLPtr(b, "download.max_connection_per_server", d.MaxConnectionPerServer)
	addYAMLPtr(b, "download.split", d.Split)
	addYAMLPtr(b, "download.min_split_size", d.MinSplitSize)
	addYAMLPtr(b, "download.max_download_limit", d.MaxDownloadLimit)
	addYAMLPtr(b, "download.max_overall_download_limit", d.MaxOverallDownloadLimit)
	addYAMLPtr(b, "download.max_upload_limit", d.MaxUploadLimit)
	addYAMLPtr(b, "download.max_overall_upload_limit", d.MaxOverallUploadLimit)
	addYAMLPtr(b, "download.max_concurrent_downloads", d.MaxConcurrentDownloads)
	if d.Header != nil {
		addYAMLSlice(b, "download.header", *d.Header)
	}
	addYAMLPtr(b, "download.user_agent", d.UserAgent)
	addYAMLPtr(b, "download.referer", d.Referer)
	addYAMLPtr(b, "download.seed_ratio", d.SeedRatio)
	addYAMLPtr(b, "download.seed_time", d.SeedTime)
	addYAMLPtr(b, "download.max_tries", d.MaxTries)
	addYAMLPtr(b, "download.retry_wait", d.RetryWait)
	addYAMLPtr(b, "download.timeout", d.Timeout)
	addYAMLPtr(b, "download.connect_timeout", d.ConnectTimeout)
	addYAMLPtr(b, "download.lowest_speed_limit", d.LowestSpeedLimit)
	addYAMLPtr(b, "download.auto_file_renaming", d.AutoFileRenaming)
	addYAMLPtr(b, "download.allow_overwrite", d.AllowOverwrite)
	addYAMLPtr(b, "download.continue", d.Continue)
	addYAMLPtr(b, "download.check_certificate", d.CheckCertificate)
	addYAMLPtr(b, "download.bt_sequential", d.BTSequential)
}

func applyDownloadKey(dst *option.GlobalOptions, spec FieldSpec, raw jsontext.Value) error {
	switch spec.Key {
	case "download.max_overall_download_limit":
		return decodeSparseJSON(raw, spec.Key, false, &dst.MaxOverallDownloadLimit)
	case "download.max_overall_upload_limit":
		return decodeSparseJSON(raw, spec.Key, false, &dst.MaxOverallUploadLimit)
	case "download.max_concurrent_downloads":
		return decodeSparseJSON(raw, spec.Key, false, &dst.MaxConcurrentDownloads)
	case "download.max_connection_per_server":
		return decodeSparseJSON(raw, spec.Key, false, &dst.MaxConnectionPerServer)
	case "download.split":
		return decodeSparseJSON(raw, spec.Key, false, &dst.Split)
	case "download.min_split_size":
		return decodeSparseJSON(raw, spec.Key, false, &dst.MinSplitSize)
	case "download.max_download_limit":
		return decodeSparseJSON(raw, spec.Key, false, &dst.MaxDownloadLimit)
	case "download.max_upload_limit":
		return decodeSparseJSON(raw, spec.Key, false, &dst.MaxUploadLimit)
	case "download.header":
		return decodeDownloadHeader(raw, spec.Key, &dst.Header)
	case "download.user_agent":
		return decodeSparseJSON(raw, spec.Key, false, &dst.UserAgent)
	case "download.referer":
		return decodeSparseJSON(raw, spec.Key, true, &dst.Referer)
	case "download.seed_ratio":
		return decodeFiniteFloat64(raw, spec.Key, &dst.SeedRatio)
	case "download.seed_time":
		return decodeSparseJSON(raw, spec.Key, false, &dst.SeedTime)
	case "download.max_tries":
		return decodeSparseJSON(raw, spec.Key, false, &dst.MaxTries)
	case "download.retry_wait":
		return decodeSparseJSON(raw, spec.Key, false, &dst.RetryWait)
	case "download.timeout":
		return decodeSparseJSON(raw, spec.Key, false, &dst.Timeout)
	case "download.connect_timeout":
		return decodeSparseJSON(raw, spec.Key, false, &dst.ConnectTimeout)
	case "download.lowest_speed_limit":
		return decodeSparseJSON(raw, spec.Key, false, &dst.LowestSpeedLimit)
	case "download.auto_file_renaming":
		return decodeSparseJSON(raw, spec.Key, false, &dst.AutoFileRenaming)
	case "download.allow_overwrite":
		return decodeSparseJSON(raw, spec.Key, false, &dst.AllowOverwrite)
	case "download.continue":
		return decodeSparseJSON(raw, spec.Key, false, &dst.Continue)
	case "download.check_certificate":
		return decodeSparseJSON(raw, spec.Key, false, &dst.CheckCertificate)
	case "download.bt_sequential":
		return decodeSparseJSON(raw, spec.Key, false, &dst.SequentialDownload)
	default:
		return fmt.Errorf("%w: unhandled key %q", ErrInvalidConfig, spec.Key)
	}
}

func decodeDownloadHeader(raw jsontext.Value, key string, dst *[]string) error {
	var headers []string
	if err := decodeSparseJSON(raw, key, true, &headers); err != nil {
		return err
	}
	if len(headers) == 0 {
		*dst = []string{}
		return nil
	}
	*dst = slices.Clone(headers)
	return nil
}

func parseDownloadEnvSparse(layer *SparseLayer, env ports.EnvPort) error {
	if err := parseDownloadIntEnvSparse(layer, env); err != nil {
		return err
	}
	if err := parseDownloadQuantityEnvSparse(layer, env); err != nil {
		return err
	}
	if err := parseDownloadDurationEnvSparse(layer, env); err != nil {
		return err
	}
	if err := parseDownloadBoolEnvSparse(layer, env); err != nil {
		return err
	}
	if v, ok := env.LookupEnv(EnvUserAgent); ok {
		if err := setSparseJSON(layer, "download.user_agent", v); err != nil {
			return err
		}
	}
	if v, ok := env.LookupEnv(EnvReferer); ok {
		if err := setSparseJSON(layer, "download.referer", v); err != nil {
			return err
		}
	}
	if v, ok := lookupNonEmpty(env, EnvSeedRatio); ok {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			if err == nil {
				err = fmt.Errorf("must be finite")
			}
			return envParseErr(EnvSeedRatio, v, err)
		}
		return setSparseJSON(layer, "download.seed_ratio", f)
	}
	return nil
}

func parseDownloadIntEnvSparse(layer *SparseLayer, env ports.EnvPort) error {
	for _, b := range []struct{ envKey, cfgKey string }{
		{EnvMaxConcurrentDownloads, "download.max_concurrent_downloads"},
		{EnvMaxConnectionPerServer, "download.max_connection_per_server"},
		{EnvSplit, "download.split"},
		{EnvMaxTries, "download.max_tries"},
	} {
		if err := parseCleanIntEnv(layer, env, b.envKey, b.cfgKey); err != nil {
			return err
		}
	}
	return nil
}

func parseDownloadQuantityEnvSparse(layer *SparseLayer, env ports.EnvPort) error {
	if err := parseByteSizeEnv(layer, env, EnvMinSplitSize, "download.min_split_size"); err != nil {
		return err
	}
	for _, b := range []struct{ envKey, cfgKey string }{
		{EnvMaxDownloadLimit, "download.max_download_limit"},
		{EnvMaxOverallDownloadLimit, "download.max_overall_download_limit"},
		{EnvMaxUploadLimit, "download.max_upload_limit"},
		{EnvMaxOverallUploadLimit, "download.max_overall_upload_limit"},
		{EnvLowestSpeedLimit, "download.lowest_speed_limit"},
	} {
		if err := parseByteRateEnv(layer, env, b.envKey, b.cfgKey); err != nil {
			return err
		}
	}
	return nil
}

func parseDownloadDurationEnvSparse(layer *SparseLayer, env ports.EnvPort) error {
	if v, ok := lookupNonEmpty(env, EnvSeedTime); ok {
		st, err := option.ParseSeedTime(v)
		if err != nil {
			return envParseErr(EnvSeedTime, v, err)
		}
		if err := setSparseJSON(layer, "download.seed_time", st.String()); err != nil {
			return err
		}
	}
	for _, b := range []struct{ envKey, cfgKey string }{
		{EnvRetryWait, "download.retry_wait"},
		{EnvTimeout, "download.timeout"},
		{EnvConnectTimeout, "download.connect_timeout"},
	} {
		if err := parseDurationEnv(layer, env, b.envKey, b.cfgKey); err != nil {
			return err
		}
	}
	return nil
}

func parseDownloadBoolEnvSparse(layer *SparseLayer, env ports.EnvPort) error {
	for _, b := range []struct{ envKey, cfgKey string }{
		{EnvAutoFileRenaming, "download.auto_file_renaming"},
		{EnvAllowOverwrite, "download.allow_overwrite"},
		{EnvContinue, "download.continue"},
		{EnvCheckCertificate, "download.check_certificate"},
		{EnvBTSequential, "download.bt_sequential"},
	} {
		if err := parseNonEmptyBoolEnv(layer, env, b.envKey, b.cfgKey); err != nil {
			return err
		}
	}
	return nil
}

func parseByteRateEnv(layer *SparseLayer, env ports.EnvPort, envKey, cfgKey string) error {
	v, ok := lookupNonEmpty(env, envKey)
	if !ok {
		return nil
	}
	rate, err := option.ParseByteRate(v)
	if err != nil {
		return envParseErr(envKey, v, err)
	}
	return setSparseJSON(layer, cfgKey, rate.String())
}
