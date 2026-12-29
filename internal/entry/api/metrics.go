package api

import (
	"bytes"
	"fmt"
	"math"
	"net/http"
	"runtime"
	"strconv"

	"github.com/wentf9/kakera/core/engine"
)

const prometheusContentType = "text/plain; version=0.0.4; charset=utf-8"

func defaultDiskLatencyBoundsSeconds() []float64 {
	return []float64{
		0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025,
		0.05, 0.1, 0.25, 0.5, 1.0, 2.5,
	}
}

func (h *Handler) handleMetrics(w http.ResponseWriter, r *http.Request) {
	counts, err := h.backend.StateCounts(r.Context())
	if err != nil {
		writeEngineError(w, err)
		return
	}
	var diskSnap DiskMetricsSnapshot
	if h.diskMetricsFunc != nil {
		diskSnap = h.diskMetricsFunc()
	}
	var btSnap BTAntiLeechMetricsSnapshot
	if h.btAntiLeechMetricsFunc != nil {
		btSnap = h.btAntiLeechMetricsFunc()
	}

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	var buf bytes.Buffer
	writeTransferAndTaskMetrics(&buf, counts)
	writeDiskMetrics(&buf, diskSnap)
	writeBTAntiLeechMetrics(&buf, btSnap)
	if h.maintenanceMetricsFunc != nil {
		writeMaintenanceMetrics(&buf, h.maintenanceMetricsFunc())
	}
	if h.automationMetricsFunc != nil {
		writeAutomationMetrics(&buf, h.automationMetricsFunc())
	}
	writeRuntimeMetrics(&buf, runtime.NumGoroutine(), ms.Alloc, ms.Sys)

	w.Header().Set("Content-Type", prometheusContentType)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func writeTransferAndTaskMetrics(buf *bytes.Buffer, counts engine.StateCounts) {
	writeMetricHeader(buf, "kakera_download_speed_bytes_per_second", "Current aggregate download speed in bytes per second.", "gauge")
	_, _ = fmt.Fprintf(buf, "kakera_download_speed_bytes_per_second %d\n", max(counts.DownloadSpeed, 0))

	writeMetricHeader(buf, "kakera_upload_speed_bytes_per_second", "Current aggregate upload speed in bytes per second.", "gauge")
	_, _ = fmt.Fprintf(buf, "kakera_upload_speed_bytes_per_second %d\n", max(counts.UploadSpeed, 0))

	writeMetricHeader(buf, "kakera_active_connections", "Current number of active download connections across all tasks.", "gauge")
	_, _ = fmt.Fprintf(buf, "kakera_active_connections %d\n", max(counts.ActiveConnections, 0))

	writeMetricHeader(buf, "kakera_tasks_by_state", "Current number of tasks partitioned by lifecycle state.", "gauge")
	stateEntries := []struct {
		state string
		count int
	}{
		{"pending", counts.Pending},
		{"resolving", counts.Resolving},
		{"active", counts.Active},
		{"paused", counts.Paused},
		{"verifying", counts.Verifying},
		{"finalizing", counts.Finalizing},
		{"seeding", counts.Seeding},
		{"completed", counts.Completed},
		{"error", counts.Error},
		{"removed", counts.Removed},
	}
	for _, entry := range stateEntries {
		_, _ = fmt.Fprintf(buf, "kakera_tasks_by_state{state=%q} %d\n", entry.state, max(entry.count, 0))
	}
}

func writeDiskMetrics(buf *bytes.Buffer, snap DiskMetricsSnapshot) {
	writeMetricHeader(buf, "kakera_disk_buffer_in_flight_bytes", "Current bytes held in flight across disk write buffers.", "gauge")
	_, _ = fmt.Fprintf(buf, "kakera_disk_buffer_in_flight_bytes %d\n", max(snap.BufferInFlightBytes, 0))

	writeMetricHeader(buf, "kakera_disk_buffer_peak_bytes", "Peak in-flight disk write buffer bytes observed.", "gauge")
	_, _ = fmt.Fprintf(buf, "kakera_disk_buffer_peak_bytes %d\n", max(snap.BufferPeakBytes, 0))

	writeMetricHeader(buf, "kakera_disk_buffer_limit_bytes", "Configured global disk write buffer memory ceiling in bytes.", "gauge")
	_, _ = fmt.Fprintf(buf, "kakera_disk_buffer_limit_bytes %d\n", max(snap.BufferLimitBytes, 0))

	writeMetricHeader(buf, "kakera_disk_buffer_waiters", "Current number of writers waiting on disk buffer budget backpressure.", "gauge")
	_, _ = fmt.Fprintf(buf, "kakera_disk_buffer_waiters %d\n", max(snap.BufferWaiters, 0))

	writeMetricHeader(buf, "kakera_disk_writes_total", "Total number of disk WriteAt operations executed.", "counter")
	_, _ = fmt.Fprintf(buf, "kakera_disk_writes_total %d\n", snap.WritesTotal)

	writeMetricHeader(buf, "kakera_disk_bytes_written_total", "Total bytes written to disk across all tasks.", "counter")
	_, _ = fmt.Fprintf(buf, "kakera_disk_bytes_written_total %d\n", snap.BytesWrittenTotal)

	writeMetricHeader(buf, "kakera_disk_write_errors_total", "Total number of failed disk write operations.", "counter")
	_, _ = fmt.Fprintf(buf, "kakera_disk_write_errors_total %d\n", snap.WriteErrorsTotal)

	writeDiskLatencyHistogram(buf, snap)
}

func writeDiskLatencyHistogram(buf *bytes.Buffer, snap DiskMetricsSnapshot) {
	writeMetricHeader(buf, "kakera_disk_write_latency_seconds", "Cumulative distribution of disk WriteAt latencies in seconds.", "histogram")
	bounds := snap.LatencyBucketBoundsSeconds
	counts := snap.LatencyBucketCounts
	if len(bounds) == 0 {
		bounds = defaultDiskLatencyBoundsSeconds()
		counts = make([]uint64, len(bounds))
	}
	var maxBucket uint64
	for i, bound := range bounds {
		if math.IsNaN(bound) || math.IsInf(bound, 0) {
			continue
		}
		var c uint64
		if i < len(counts) {
			c = counts[i]
		}
		if c < maxBucket {
			c = maxBucket
		}
		maxBucket = c
		_, _ = fmt.Fprintf(
			buf,
			"kakera_disk_write_latency_seconds_bucket{le=%q} %d\n",
			strconv.FormatFloat(bound, 'g', -1, 64),
			c,
		)
	}
	totalCount := max(snap.WritesTotal, maxBucket)
	sumSec := snap.WriteLatencySumSeconds
	if math.IsNaN(sumSec) || math.IsInf(sumSec, 0) || sumSec < 0 {
		sumSec = 0
	}
	_, _ = fmt.Fprintf(buf, "kakera_disk_write_latency_seconds_bucket{le=\"+Inf\"} %d\n", totalCount)
	_, _ = fmt.Fprintf(buf, "kakera_disk_write_latency_seconds_sum %s\n", strconv.FormatFloat(sumSec, 'g', -1, 64))
	_, _ = fmt.Fprintf(buf, "kakera_disk_write_latency_seconds_count %d\n", totalCount)
}

func writeBTAntiLeechMetrics(buf *bytes.Buffer, snap BTAntiLeechMetricsSnapshot) {
	writeMetricHeader(buf, "kakera_bt_anti_leech_active_bans", "Current number of unexpired dynamic BitTorrent anti-leech bans.", "gauge")
	_, _ = fmt.Fprintf(buf, "kakera_bt_anti_leech_active_bans %d\n", max(snap.ActiveBans, 0))

	writeMetricHeader(buf, "kakera_bt_anti_leech_static_blocked_cidrs", "Current number of active static BitTorrent anti-leech blocked CIDR rules.", "gauge")
	_, _ = fmt.Fprintf(buf, "kakera_bt_anti_leech_static_blocked_cidrs %d\n", max(snap.StaticBlockedCIDRs, 0))

	writeMetricHeader(buf, "kakera_bt_anti_leech_subscribed_cidrs", "Current number of active BitTorrent anti-leech CIDRs loaded from external rule subscriptions.", "gauge")
	_, _ = fmt.Fprintf(buf, "kakera_bt_anti_leech_subscribed_cidrs %d\n", max(snap.SubscribedCIDRs, 0))

	writeMetricHeader(
		buf,
		"kakera_bt_anti_leech_subscribed_patterns",
		"Current number of active BitTorrent anti-leech peer ID and client-name patterns loaded from external rule subscriptions.",
		"gauge",
	)
	_, _ = fmt.Fprintf(buf, "kakera_bt_anti_leech_subscribed_patterns %d\n", max(snap.SubscribedPatterns, 0))

	writeMetricHeader(buf, "kakera_bt_anti_leech_tracked_peers", "Current number of cross-reconnect BitTorrent anti-leech progress tracker entries.", "gauge")
	_, _ = fmt.Fprintf(buf, "kakera_bt_anti_leech_tracked_peers %d\n", max(snap.TrackedPeers, 0))

	writeMetricHeader(buf, "kakera_bt_anti_leech_stall_paused_torrents", "Current number of public BitTorrent torrents with upload paused due to download stall.", "gauge")
	_, _ = fmt.Fprintf(buf, "kakera_bt_anti_leech_stall_paused_torrents %d\n", max(snap.StallPausedTorrents, 0))

	writeMetricHeader(buf, "kakera_bt_anti_leech_blocked_connections_total", "Total number of BitTorrent connections rejected by the anti-leech IP blocklist.", "counter")
	_, _ = fmt.Fprintf(buf, "kakera_bt_anti_leech_blocked_connections_total %d\n", snap.BlockedConnectionsTotal)

	writeMetricHeader(buf, "kakera_bt_anti_leech_stall_pauses_total", "Total number of public BitTorrent upload pauses triggered by download stall.", "counter")
	_, _ = fmt.Fprintf(buf, "kakera_bt_anti_leech_stall_pauses_total %d\n", snap.StallPausesTotal)

	writeMetricHeader(buf, "kakera_bt_anti_leech_bans_total", "Total number of BitTorrent anti-leech bans created by reason.", "counter")
	banEntries := []struct {
		reason string
		count  uint64
	}{
		{"peer_id", snap.BansPeerID},
		{"client_name", snap.BansClientName},
		{"progress_rewind", snap.BansProgressRewind},
		{"progress_stall", snap.BansProgressStall},
		{"excessive_upload", snap.BansExcessiveUpload},
		{"manual", snap.BansManual},
	}
	for _, entry := range banEntries {
		_, _ = fmt.Fprintf(buf, "kakera_bt_anti_leech_bans_total{reason=%q} %d\n", entry.reason, entry.count)
	}

	writeMetricHeader(buf, "kakera_bt_anti_leech_observed_total", "Total number of BitTorrent anti-leech log_only observations by reason.", "counter")
	observedEntries := []struct {
		reason string
		count  uint64
	}{
		{"peer_id", snap.ObservedPeerID},
		{"client_name", snap.ObservedClientName},
		{"progress_rewind", snap.ObservedProgressRewind},
		{"progress_stall", snap.ObservedProgressStall},
		{"excessive_upload", snap.ObservedExcessiveUpload},
		{"stall_pause", snap.ObservedStallPause},
	}
	for _, entry := range observedEntries {
		_, _ = fmt.Fprintf(buf, "kakera_bt_anti_leech_observed_total{reason=%q} %d\n", entry.reason, entry.count)
	}

	writeMetricHeader(buf, "kakera_bt_anti_leech_rule_refreshes_total", "Total number of BitTorrent anti-leech external rule subscription refreshes by outcome.", "counter")
	_, _ = fmt.Fprintf(buf, "kakera_bt_anti_leech_rule_refreshes_total{result=\"ok\"} %d\n", snap.RuleRefreshesOK)
	_, _ = fmt.Fprintf(buf, "kakera_bt_anti_leech_rule_refreshes_total{result=\"error\"} %d\n", snap.RuleRefreshesError)

	writeMetricHeader(buf, "kakera_bt_anti_leech_persist_errors_total", "Total number of failed BitTorrent anti-leech ban persistence operations.", "counter")
	_, _ = fmt.Fprintf(buf, "kakera_bt_anti_leech_persist_errors_total %d\n", snap.PersistErrorsTotal)
}

func writeMaintenanceMetrics(buf *bytes.Buffer, snap MaintenanceMetricsSnapshot) {
	writeMetricHeader(buf, "kakera_history_cleanup_deleted_total", "Total number of terminal history records pruned by auto-cleanup.", "counter")
	_, _ = fmt.Fprintf(buf, "kakera_history_cleanup_deleted_total %d\n", snap.HistoryCleanupDeletedTotal)

	lowVal := 0
	if snap.DiskGuardLowSpace {
		lowVal = 1
	}
	writeMetricHeader(buf, "kakera_disk_guard_low_space", "Whether the runtime disk-space guard currently detects low free space (1=low, 0=ok).", "gauge")
	_, _ = fmt.Fprintf(buf, "kakera_disk_guard_low_space %d\n", lowVal)

	writeMetricHeader(buf, "kakera_disk_guard_min_available_bytes", "Lowest available bytes observed across watched directories by the disk-space guard.", "gauge")
	_, _ = fmt.Fprintf(buf, "kakera_disk_guard_min_available_bytes %d\n", snap.DiskGuardMinAvailableBytes)

	writeMetricHeader(buf, "kakera_disk_guard_pauses_total", "Total number of tasks paused by the runtime disk-space guard.", "counter")
	_, _ = fmt.Fprintf(buf, "kakera_disk_guard_pauses_total %d\n", snap.DiskGuardPausesTotal)
}

func writeAutomationMetrics(buf *bytes.Buffer, snap AutomationMetricsSnapshot) {
	writeMetricHeader(buf, "kakera_automation_watch_dirs_active", "Current number of active watch directories.", "gauge")
	_, _ = fmt.Fprintf(buf, "kakera_automation_watch_dirs_active %d\n", max(snap.WatchDirsActive, 0))

	writeMetricHeader(buf, "kakera_automation_watch_scans_total", "Total number of watch directory scans completed.", "counter")
	_, _ = fmt.Fprintf(buf, "kakera_automation_watch_scans_total %d\n", snap.WatchScansTotal)

	writeMetricHeader(buf, "kakera_automation_watch_files_total", "Total number of watch directory files processed by outcome.", "counter")
	watchFileEntries := []struct {
		result string
		count  uint64
	}{
		{"enqueued", snap.WatchFilesEnqueuedTotal},
		{"duplicate", snap.WatchFilesDuplicateTotal},
		{"error", snap.WatchFilesErrorTotal},
	}
	for _, entry := range watchFileEntries {
		_, _ = fmt.Fprintf(buf, "kakera_automation_watch_files_total{result=%q} %d\n", entry.result, entry.count)
	}

	writeMetricHeader(buf, "kakera_automation_rss_feeds_active", "Current number of enabled RSS feeds.", "gauge")
	_, _ = fmt.Fprintf(buf, "kakera_automation_rss_feeds_active %d\n", max(snap.RSSFeedsActive, 0))

	writeMetricHeader(buf, "kakera_automation_rss_rules_active", "Current number of enabled RSS rules.", "gauge")
	_, _ = fmt.Fprintf(buf, "kakera_automation_rss_rules_active %d\n", max(snap.RSSRulesActive, 0))

	writeMetricHeader(buf, "kakera_automation_rss_polls_total", "Total number of RSS feed polls completed by outcome.", "counter")
	rssPollEntries := []struct {
		result string
		count  uint64
	}{
		{"ok", snap.RSSPollsOKTotal},
		{"not_modified", snap.RSSPollsNotModifiedTotal},
		{"error", snap.RSSPollsErrorTotal},
	}
	for _, entry := range rssPollEntries {
		_, _ = fmt.Fprintf(buf, "kakera_automation_rss_polls_total{result=%q} %d\n", entry.result, entry.count)
	}

	writeMetricHeader(buf, "kakera_automation_rss_items_total", "Total number of RSS feed items processed by outcome.", "counter")
	rssItemEntries := []struct {
		result string
		count  uint64
	}{
		{"seeded", snap.RSSItemsSeededTotal},
		{"enqueued", snap.RSSItemsEnqueuedTotal},
		{"duplicate", snap.RSSItemsDuplicateTotal},
		{"episode_dup", snap.RSSItemsEpisodeDupTotal},
		{"filtered", snap.RSSItemsFilteredTotal},
		{"error", snap.RSSItemsErrorTotal},
	}
	for _, entry := range rssItemEntries {
		_, _ = fmt.Fprintf(buf, "kakera_automation_rss_items_total{result=%q} %d\n", entry.result, entry.count)
	}

	writeMetricHeader(buf, "kakera_automation_relocate_rules_active", "Current number of enabled relocate rules.", "gauge")
	_, _ = fmt.Fprintf(buf, "kakera_automation_relocate_rules_active %d\n", max(snap.RelocateRulesActive, 0))

	writeMetricHeader(buf, "kakera_automation_relocate_runs_total", "Total number of relocate reconciliation passes completed.", "counter")
	_, _ = fmt.Fprintf(buf, "kakera_automation_relocate_runs_total %d\n", snap.RelocateRunsTotal)

	writeMetricHeader(buf, "kakera_automation_relocate_relocated_total", "Total number of tasks relocated by automation.", "counter")
	_, _ = fmt.Fprintf(buf, "kakera_automation_relocate_relocated_total %d\n", snap.RelocateRelocatedTotal)

	writeMetricHeader(buf, "kakera_automation_relocate_ambiguous_total", "Total number of relocate evaluations aborted due to ambiguous matches.", "counter")
	_, _ = fmt.Fprintf(buf, "kakera_automation_relocate_ambiguous_total %d\n", snap.RelocateAmbiguousTotal)

	writeMetricHeader(buf, "kakera_automation_relocate_settling_total", "Total number of relocate candidates deferred by settle delay.", "counter")
	_, _ = fmt.Fprintf(buf, "kakera_automation_relocate_settling_total %d\n", snap.RelocateSettlingTotal)

	writeMetricHeader(buf, "kakera_automation_relocate_errors_total", "Total number of relocate evaluation or execution errors.", "counter")
	_, _ = fmt.Fprintf(buf, "kakera_automation_relocate_errors_total %d\n", snap.RelocateErrorsTotal)
}

func writeRuntimeMetrics(buf *bytes.Buffer, goroutines int, allocBytes, sysBytes uint64) {
	writeMetricHeader(buf, "kakera_goroutines", "Current number of live goroutines in the Kakera process.", "gauge")
	_, _ = fmt.Fprintf(buf, "kakera_goroutines %d\n", max(goroutines, 0))

	writeMetricHeader(buf, "kakera_memory_alloc_bytes", "Current bytes of allocated heap objects.", "gauge")
	_, _ = fmt.Fprintf(buf, "kakera_memory_alloc_bytes %d\n", allocBytes)

	writeMetricHeader(buf, "kakera_memory_sys_bytes", "Total bytes of memory obtained from the OS.", "gauge")
	_, _ = fmt.Fprintf(buf, "kakera_memory_sys_bytes %d\n", sysBytes)
}

func writeMetricHeader(buf *bytes.Buffer, name, help, metricType string) {
	_, _ = fmt.Fprintf(buf, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, metricType)
}
