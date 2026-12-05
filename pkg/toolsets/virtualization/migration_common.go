package virtualization

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/harvester/harvester-mcp-server/pkg/response"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	// migrationToolsSet is the toolset of the VM Migration agent. Tools tagged with
	// toolsSetBoth are loaded by both the SUSE Virtualization agent and the VM Migration agent.
	migrationToolsSet = "vm-migration"
	toolsSetBoth      = toolsSet + "," + migrationToolsSet

	// Steve types used by the Rancher UI to link to migration resources.
	steveTypeVirtualMachineImport = "migration.harvesterhci.io.virtualmachineimport"
	steveTypeForkliftPlan         = "forklift.konveyor.io.plan"
)

// nowFunc returns the current time. Tests override it to get stable durations.
var nowFunc = time.Now

// nestedString returns the string at the given path or "" if it is missing.
func nestedString(obj map[string]any, fields ...string) string {
	v, _, _ := unstructured.NestedString(obj, fields...)
	return v
}

// nestedSlice returns the slice of objects at the given path, skipping entries that are not objects.
func nestedSlice(obj map[string]any, fields ...string) []map[string]any {
	raw, found, err := unstructured.NestedFieldNoCopy(obj, fields...)
	if !found || err != nil {
		return nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// nestedInt64 returns the integer at the given path, accepting int64 and float64 JSON numbers.
func nestedInt64(obj map[string]any, fields ...string) (int64, bool) {
	raw, found, err := unstructured.NestedFieldNoCopy(obj, fields...)
	if !found || err != nil {
		return 0, false
	}
	switch v := raw.(type) {
	case int64:
		return v, true
	case int:
		return int64(v), true
	case float64:
		return int64(v), true
	}
	return 0, false
}

// nestedBool returns the boolean at the given path or false if it is missing.
func nestedBool(obj map[string]any, fields ...string) bool {
	v, _, _ := unstructured.NestedBool(obj, fields...)
	return v
}

// parseTime parses an RFC 3339 timestamp; it returns the zero time on error.
func parseTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// formatDuration renders a duration rounded to seconds, e.g. "1h2m3s".
func formatDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	return d.Round(time.Second).String()
}

// durationBetween returns the formatted duration between started and completed.
// If completed is empty and running is true, the duration until now is returned.
func durationBetween(started, completed string, running bool) string {
	start := parseTime(started)
	if start.IsZero() {
		return ""
	}
	end := parseTime(completed)
	if end.IsZero() {
		if !running {
			return ""
		}
		end = nowFunc()
	}
	return formatDuration(end.Sub(start))
}

// condition is a compact view of a status condition.
type condition struct {
	Type     string `json:"type"`
	Status   string `json:"status"`
	Reason   string `json:"reason,omitempty"`
	Category string `json:"category,omitempty"`
	Message  string `json:"message,omitempty"`
	Time     string `json:"time,omitempty"`
}

// readConditions converts a list of status conditions into the compact form.
// It understands both the Kubernetes/Forklift (lastTransitionTime) and
// wrangler (lastUpdateTime) layouts.
func readConditions(items []map[string]any) []condition {
	out := make([]condition, 0, len(items))
	for _, c := range items {
		t := nestedString(c, "lastTransitionTime")
		if t == "" {
			t = nestedString(c, "lastUpdateTime")
		}
		out = append(out, condition{
			Type:     nestedString(c, "type"),
			Status:   nestedString(c, "status"),
			Reason:   nestedString(c, "reason"),
			Category: nestedString(c, "category"),
			Message:  nestedString(c, "message"),
			Time:     t,
		})
	}
	return out
}

// findCondition returns the condition of the given type with status True, or nil.
func findCondition(conds []condition, condType string) *condition {
	for i := range conds {
		if strings.EqualFold(conds[i].Type, condType) && strings.EqualFold(conds[i].Status, "True") {
			return &conds[i]
		}
	}
	return nil
}

// uiContext builds a UI context entry so the Rancher UI can link to a resource.
func uiContext(obj *unstructured.Unstructured, cluster, steveType string) response.UIContext {
	return response.UIContext{
		Namespace: obj.GetNamespace(),
		Kind:      obj.GetKind(),
		Cluster:   cluster,
		Name:      obj.GetName(),
		Type:      steveType,
	}
}

var (
	// errorLinePattern matches log lines that usually explain a failure.
	errorLinePattern = regexp.MustCompile(`(?i)(error|fail|fatal|panic|denied|refused|timed out|timeout|not found|no such|unable|cannot|could not|invalid|unsupported|conflict|level=warn|warning)`)

	// noiseLinePattern matches libguestfs/guestfsd debug lines. virt-v2v runs with
	// tracing enabled and logs many "(error)" trace results even on successful
	// conversions, so these lines are dropped unless they are virt-v2v errors.
	// The libguestfs appliance boot (kernel, /init, systemd-tmpfiles, udev) is also logged and is
	// full of harmless "failed"/"not found" lines, so those are dropped as well.
	noiseLinePattern = regexp.MustCompile(`^(libguestfs: (trace|debug|command)|guestfsd: |commandrvf: |chroot: |supermin: |nbdkit: debug:|` +
		`\[\s*\d+\.\d{4,}\]|/init: |/usr/lib/tmpfiles\.d/|Failed to determine unit we run in|no such user|cat: /proc/|eth\d+: |\\t|\s|` +
		`\S+\s+\d+\s+\d+(\s|$))`) // the last alternative is lsmod output inside the appliance

	// ansiPattern matches terminal color escape sequences.
	// virt-v2v quotes appliance output, so the escape can also appear as the literal text "\x1b".
	ansiPattern = regexp.MustCompile(`(\x1b|\\x1b)\[[0-9;]*[A-Za-z]`)

	// virtV2vErrorPattern matches the fatal error line printed by virt-v2v.
	virtV2vErrorPattern = regexp.MustCompile(`(?i)^virt-v2v(-in-place)?: error:`)

	// v2vProgressPattern matches virt-v2v stage markers such as "[  75.5] Inspecting the source".
	v2vProgressPattern = regexp.MustCompile(`^\[\s*\d+\.\d+\]\s+\S`)
)

// filteredLog is the result of filtering a container log.
type filteredLog struct {
	LinesRead      int      `json:"linesRead"`
	Lines          []string `json:"lines"`
	LastProgress   string   `json:"lastProgress,omitempty"`
	ProgressMarker []string `json:"progressMarkers,omitempty"`
	Truncated      bool     `json:"truncated,omitempty"`
}

// filterLogLines keeps the lines that are useful to diagnose a migration.
//   - errorsOnly=false keeps every line (still capped at maxLines, newest kept).
//   - errorsOnly=true keeps error-like lines, drops libguestfs trace noise, always keeps virt-v2v errors.
//   - match, when set, keeps only lines containing it (case-insensitive), e.g. a plan or import name in a shared controller log.
//
// virt-v2v progress markers are collected separately so the caller can build a timeline.
func filterLogLines(raw string, errorsOnly bool, match string, maxLines int) filteredLog {
	res := filteredLog{}
	lowerMatch := strings.ToLower(match)
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		line = strings.TrimRight(ansiPattern.ReplaceAllString(line, ""), " \t")
		if line == "" {
			continue
		}
		res.LinesRead++

		if v2vProgressPattern.MatchString(line) {
			res.LastProgress = line
			res.ProgressMarker = append(res.ProgressMarker, line)
		}

		if lowerMatch != "" && !strings.Contains(strings.ToLower(line), lowerMatch) {
			continue
		}

		if errorsOnly {
			if !virtV2vErrorPattern.MatchString(line) {
				if noiseLinePattern.MatchString(line) || !errorLinePattern.MatchString(line) {
					continue
				}
			}
			// Repeated error lines add no information.
			if seen[line] {
				continue
			}
			seen[line] = true
		}
		res.Lines = append(res.Lines, line)
	}

	if maxLines > 0 && len(res.Lines) > maxLines {
		res.Lines = res.Lines[len(res.Lines)-maxLines:]
		res.Truncated = true
	}
	// Keep only the last progress markers: they are enough to show where the conversion was.
	const maxMarkers = 15
	if len(res.ProgressMarker) > maxMarkers {
		res.ProgressMarker = res.ProgressMarker[len(res.ProgressMarker)-maxMarkers:]
	}
	return res
}

// requireParams returns an error naming the first empty required parameter.
func requireParams(pairs ...string) error {
	for i := 0; i+1 < len(pairs); i += 2 {
		if strings.TrimSpace(pairs[i+1]) == "" {
			return fmt.Errorf("parameter %q is required", pairs[i])
		}
	}
	return nil
}
