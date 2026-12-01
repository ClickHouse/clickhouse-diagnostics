package main

import (
	"fmt"
	"strings"
	"testing"
)

var gib = float64(1 << 30)

// memBundle is a single-node bundle shaped like a real incident: tracked
// memory near the server limit, almost none of it held by queries, merges
// or caches, and a huge metadata cache of an object-storage-with-Keeper disk.
func memBundle(tracked, cacheObjects float64, hours []float64) map[string][]map[string]any {
	metrics := []map[string]any{
		{"metric": "MemoryTracking", "value": fmt.Sprint(int64(tracked))},
		{"metric": "MetadataFromKeeperCacheObjects", "value": fmt.Sprint(int64(cacheObjects))},
		{"metric": "MarkCacheBytes", "value": fmt.Sprint(int64(0.84 * gib))},
		{"metric": "MergesMutationsMemoryTracking", "value": fmt.Sprint(int64(0.76 * gib))},
		{"metric": "QueryConditionCacheBytes", "value": fmt.Sprint(int64(0.1 * gib))},
	}
	async := []map[string]any{
		{"metric": "jemalloc.allocated", "value": fmt.Sprint(tracked * 1.015)},
		{"metric": "jemalloc.resident", "value": fmt.Sprint(tracked * 1.075)},
		{"metric": "MemoryResident", "value": fmt.Sprint(tracked * 1.037)},
		{"metric": "OSMemoryTotal", "value": fmt.Sprint(125.78 * gib)},
		{"metric": "TotalPrimaryKeyBytesInMemoryAllocated", "value": fmt.Sprint(0.26 * gib)},
		{"metric": "QueriesMemoryUsage", "value": fmt.Sprint(0.03 * gib)},
		// On-disk cache: must never be counted as memory.
		{"metric": "FilesystemCacheBytes", "value": fmt.Sprint(326.0 * gib)},
	}
	var ml []map[string]any
	for i, h := range hours {
		ml = append(ml, map[string]any{"time": fmt.Sprintf("2026-10-29 %02d:00:00", i), "avg_memory_tracking_bytes": fmt.Sprint(int64(h * gib))})
	}
	return map[string][]map[string]any{
		"system.metrics":              metrics,
		"system.asynchronous_metrics": async,
		"system.server_settings":      {{"name": "max_server_memory_usage", "value": fmt.Sprint(int64(100.88 * gib))}},
		"system.metric_log_7_days":    ml,
	}
}

// HC-5.1 / HC-5.10 / P-70: memory near the limit is reported, what holds it
// is accounted for, and a metadata cache that explains the rest is named
// with its mitigation and the time left.
func TestInspectBundle_MemoryComposition(t *testing.T) {
	rising := []float64{}
	for i := 0; i <= 12; i++ { // +0.55 GiB an hour, like a 13 GiB/day leak
		rising = append(rising, 88.5+0.55*float64(i))
	}
	out := runPrepassAZL(t, memBundle(95.05*gib, 228177555, rising))
	for _, want := range []string{
		"HC-5.1", "tracked memory 95.05 GiB = 94 % of the server limit (100.88 GiB)",
		"rising 13.2 GiB a day", "about 10 h to the limit",
		"HC-5.10", "not held by queries, merges or caches",
		"MetadataFromKeeperCacheObjects = 228,177,555",
		"P-70", "SYSTEM DROP DISK METADATA CACHE",
		"allocations, not fragmentation",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("pre-pass lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "326") {
		t.Errorf("the on-disk filesystem cache is counted as memory:\n%s", out)
	}

	// The same memory with a small metadata cache: unexplained memory is
	// reported, but this pattern is not named.
	out = runPrepassAZL(t, memBundle(95.05*gib, 640000, rising))
	if !strings.Contains(out, "not held by queries, merges or caches") || strings.Contains(out, "P-70") {
		t.Errorf("small cache: want HC-5.10 without P-70:\n%s", out)
	}

	// A healthy server: nothing about memory.
	out = runPrepassAZL(t, memBundle(20*gib, 3000000, []float64{19, 19.5, 20}))
	if strings.Contains(out, "HC-5.1") || strings.Contains(out, "HC-5.10") {
		t.Errorf("healthy server reported:\n%s", out)
	}
}

// Cloud (and an onprem run switched to cloud collection): system.metrics
// carries every replica, so the hosts are ranked and the ones whose cache
// stays small are named — the cluster view the engineer had to ask for.
func TestInspectBundle_MemoryCompositionPerHost(t *testing.T) {
	var metrics []map[string]any
	add := func(h string, tracked, objects float64) {
		metrics = append(metrics,
			map[string]any{"hostname": h, "metric": "MemoryTracking", "value": fmt.Sprint(int64(tracked))},
			map[string]any{"hostname": h, "metric": "MetadataFromKeeperCacheObjects", "value": fmt.Sprint(int64(objects))})
	}
	add("node-a", 92*gib, 224500000)
	add("node-b", 91.1*gib, 219900000)
	add("node-c", 24*gib, 25000000)
	add("node-d", 19.4*gib, 3500000)
	out := runPrepassAZL(t, map[string][]map[string]any{
		"system.metrics":         metrics,
		"system.server_settings": {{"name": "max_server_memory_usage", "value": fmt.Sprint(int64(100.88 * gib))}},
	})
	for _, want := range []string{"P-70", "node-a 92.0 GiB / 224.5M objects", "node-b 91.1 GiB / 219.9M objects", "stay small: node-d"} {
		if !strings.Contains(out, want) {
			t.Errorf("pre-pass lacks %q:\n%s", want, out)
		}
	}
}

// Review: with max_server_memory_usage = 0 (auto) the server's limit is the
// ratio of the memory it may use — the cgroup ceiling in a container, not
// the host's RAM.
func TestInspectBundle_MemoryLimitFromCgroup(t *testing.T) {
	b := memBundle(85*gib, 228177555, nil)
	b["system.server_settings"] = []map[string]any{
		{"name": "max_server_memory_usage", "value": "0"},
		{"name": "max_server_memory_usage_to_ram_ratio", "value": "0.9"},
	}
	b["system.asynchronous_metrics"] = append(b["system.asynchronous_metrics"],
		map[string]any{"metric": "CGroupMemoryTotal", "value": fmt.Sprint(100 * gib)})
	for i, r := range b["system.asynchronous_metrics"] {
		if r["metric"] == "OSMemoryTotal" {
			b["system.asynchronous_metrics"][i] = map[string]any{"metric": "OSMemoryTotal", "value": fmt.Sprint(512 * gib)}
		}
	}
	out := runPrepassAZL(t, b)
	if !strings.Contains(out, "= 94 % of the server limit (90.00 GiB)") || !strings.Contains(out, "P-70") {
		t.Errorf("the cgroup ceiling is not the limit:\n%s", out)
	}
}

// Review: on 25.x the byte-counted caches are in asynchronous_metrics, not
// metrics; they still explain memory.
func TestInspectBundle_MemoryCachesFromAsync(t *testing.T) {
	b := memBundle(95.05*gib, 640000, nil)
	b["system.asynchronous_metrics"] = append(b["system.asynchronous_metrics"],
		map[string]any{"metric": "UncompressedCacheBytes", "value": fmt.Sprint(80 * gib)})
	if out := runPrepassAZL(t, b); strings.Contains(out, "HC-5.10") {
		t.Errorf("a cache reported in asynchronous_metrics is counted as unexplained:\n%s", out)
	}
}

// Review: the worst host is the one closest to ITS limit, not the largest.
func TestInspectBundle_MemoryWorstHostByShare(t *testing.T) {
	var metrics, async []map[string]any
	for _, h := range []struct {
		name         string
		tracked, ram float64
	}{{"big", 170 * gib, 200 * gib}, {"small", 43 * gib, 50 * gib}} {
		metrics = append(metrics, map[string]any{"hostname": h.name, "metric": "MemoryTracking", "value": fmt.Sprint(int64(h.tracked))})
		async = append(async, map[string]any{"hostname": h.name, "metric": "OSMemoryTotal", "value": fmt.Sprint(h.ram)})
	}
	out := runPrepassAZL(t, map[string][]map[string]any{
		"system.metrics": metrics, "system.asynchronous_metrics": async,
		"system.server_settings": {{"name": "max_server_memory_usage", "value": "0"}, {"name": "max_server_memory_usage_to_ram_ratio", "value": "0.9"}},
	})
	if !strings.Contains(out, "**critical** (memory) server memory close to its limit") || !strings.Contains(out, "= 96 % of the server limit (45.00 GiB) on small") {
		t.Errorf("want the host nearest its limit, critical:\n%s", out)
	}
}

// Review: hours without samples are not rows; the slope is fitted against
// the hours' own timestamps.
func TestInspectBundle_MemorySlopeAcrossGaps(t *testing.T) {
	b := memBundle(95*gib, 228177555, nil)
	var ml []map[string]any
	for _, h := range []int{0, 1, 2, 20, 21, 22, 23} { // a 17 h gap; +0.25 GiB per real hour
		ml = append(ml, map[string]any{"time": fmt.Sprintf("2026-10-28 %02d:00:00", h), "avg_memory_tracking_bytes": fmt.Sprint(int64((89.25 + 0.25*float64(h)) * gib))})
	}
	b["system.metric_log_7_days"] = ml
	out := runPrepassAZL(t, b)
	if !strings.Contains(out, "rising 6.0 GiB a day over 23 h of metric_log") {
		t.Errorf("slope or span wrong across a gap:\n%s", out)
	}
}

// Review: P-70 says "consistent with", requires the cache to cover most of
// the tracked memory, and puts the confirming check before the drop.
func TestInspectBundle_MemoryP70Wording(t *testing.T) {
	out := runPrepassAZL(t, memBundle(95.05*gib, 228177555, nil))
	for _, want := range []string{"consistent with P-70", "confirm first", "MetadataFromKeeperCacheObjects"} {
		if !strings.Contains(out, want) {
			t.Errorf("P-70 lacks %q:\n%s", want, out)
		}
	}
	// 80M objects ≈ 27 GiB: half of the ~53 GiB unexplained (the old rule
	// fired) but far from most of the 95 GiB tracked — no P-70.
	b := memBundle(95.05*gib, 80000000, nil)
	b["system.metrics"] = append(b["system.metrics"], map[string]any{"metric": "UncompressedCacheBytes", "value": fmt.Sprint(int64(40 * gib))})
	if out := runPrepassAZL(t, b); strings.Contains(out, "P-70") {
		t.Errorf("P-70 named when the cache covers a minority of memory:\n%s", out)
	}
}
