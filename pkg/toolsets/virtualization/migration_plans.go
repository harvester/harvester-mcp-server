package virtualization

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/harvester/harvester-mcp-server/internal/middleware"
	"github.com/harvester/harvester-mcp-server/pkg/client"
	"github.com/harvester/harvester-mcp-server/pkg/response"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Forklift step names (github.com/kubev2v/forklift pkg/controller/plan/migrator/base/doc.go).
const (
	stepInitialize      = "Initialize"
	stepCutover         = "Cutover"
	stepDiskAllocation  = "DiskAllocation"
	stepDiskTransfer    = "DiskTransfer"
	stepImageConversion = "ImageConversion"
	stepDiskTransferV2v = "DiskTransferV2v"
	stepVMCreation      = "VirtualMachineCreation"
	stepPreflight       = "PreflightInspection"
)

type listMigrationPlansParams struct {
	Cluster   string `json:"cluster" jsonschema:"the name or ID of the Harvester cluster to query"`
	Namespace string `json:"namespace,omitempty" jsonschema:"the namespace of the migration plans (the SUSE VM Migration Toolkit uses 'forklift'); omit to list plans across all namespaces"`
}

type getMigrationPlanStatusParams struct {
	Cluster   string `json:"cluster" jsonschema:"the name or ID of the Harvester cluster to query"`
	Namespace string `json:"namespace" jsonschema:"the namespace of the migration plan (usually 'forklift')"`
	Name      string `json:"name" jsonschema:"the name of the migration plan"`
	VM        string `json:"vm,omitempty" jsonschema:"optional source VM name or ID to return only that VM's pipeline"`
}

// planVMSummary is a one-line status of a VM in a plan.
type planVMSummary struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Phase       string `json:"phase,omitempty"`
	State       string `json:"state"`
	CurrentStep string `json:"currentStep,omitempty"`
	FailedStep  string `json:"failedStep,omitempty"`
	Error       string `json:"error,omitempty"`
}

// planSummary is the compact view of a Plan returned by listMigrationPlans.
type planSummary struct {
	Name            string          `json:"name"`
	Namespace       string          `json:"namespace"`
	State           string          `json:"state"`
	Type            string          `json:"type"`
	SourceProvider  string          `json:"sourceProvider,omitempty"`
	TargetNamespace string          `json:"targetNamespace,omitempty"`
	NetworkMap      string          `json:"networkMap,omitempty"`
	StorageMap      string          `json:"storageMap,omitempty"`
	VMCount         int             `json:"vmCount"`
	Started         string          `json:"started,omitempty"`
	Completed       string          `json:"completed,omitempty"`
	Duration        string          `json:"duration,omitempty"`
	Created         string          `json:"created,omitempty"`
	Blockers        []string        `json:"blockers,omitempty"`
	VMs             []planVMSummary `json:"vms,omitempty"`
}

// pipelineStep is one row of a VM timeline.
type pipelineStep struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Phase       string   `json:"phase"`
	Started     string   `json:"started,omitempty"`
	Completed   string   `json:"completed,omitempty"`
	Duration    string   `json:"duration,omitempty"`
	Progress    string   `json:"progress,omitempty"`
	Percent     *int64   `json:"percent,omitempty"`
	Error       []string `json:"error,omitempty"`
	Logs        string   `json:"logs,omitempty"`
}

// warmStatus summarizes warm migration precopies.
type warmStatus struct {
	Successes     int64  `json:"successes"`
	Failures      int64  `json:"failures"`
	Precopies     int    `json:"precopies"`
	NextPrecopyAt string `json:"nextPrecopyAt,omitempty"`
	LastPrecopy   string `json:"lastPrecopy,omitempty"`
}

// vmPipeline is the detailed status of one VM in the plan's current migration.
type vmPipeline struct {
	planVMSummary
	NewName    string         `json:"newName,omitempty"`
	Started    string         `json:"started,omitempty"`
	Completed  string         `json:"completed,omitempty"`
	Duration   string         `json:"duration,omitempty"`
	Pipeline   []pipelineStep `json:"pipeline"`
	Conditions []condition    `json:"conditions,omitempty"`
	Warm       *warmStatus    `json:"warm,omitempty"`
}

// planStatusResult is returned by getMigrationPlanStatus.
type planStatusResult struct {
	Summary    planSummary  `json:"summary"`
	Conditions []condition  `json:"conditions,omitempty"`
	Migrations []string     `json:"migrations,omitempty"`
	Cutover    string       `json:"cutover,omitempty"`
	VMs        []vmPipeline `json:"vms"`
	Hints      []string     `json:"hints,omitempty"`
}

// listMigrationPlans lists Forklift (SUSE VM Migration Toolkit) Plans with one summary line per VM.
func (t *Tools) listMigrationPlans(ctx context.Context, toolReq *mcp.CallToolRequest, params listMigrationPlansParams) (*mcp.CallToolResult, any, error) {
	zap.L().Debug("listMigrationPlans called", zap.String("cluster", params.Cluster), zap.String("namespace", params.Namespace))

	plans, err := t.client.GetResources(ctx, client.ListParams{
		Cluster:   params.Cluster,
		Kind:      "forkliftplan",
		Namespace: params.Namespace,
		Token:     middleware.Token(ctx),
	})
	if err != nil {
		zap.L().Error("failed to list migration plans", zap.String("tool", "listMigrationPlans"), zap.Error(err))
		return nil, nil, fmt.Errorf("failed to list migration plans (is the forklift-operator add-on enabled and a ForkliftController created?): %w", err)
	}

	summaries := make([]planSummary, 0, len(plans))
	links := make([]response.UIContext, 0, len(plans))
	for _, p := range plans {
		summaries = append(summaries, summarizePlan(p))
		links = append(links, uiContext(p, params.Cluster, steveTypeForkliftPlan))
	}
	sort.Slice(summaries, func(i, j int) bool { return summaries[i].Created > summaries[j].Created })

	var data any = summaries
	if len(summaries) == 0 {
		data = "no migration plans found"
	}
	mcpResponse, err := response.CreateMcpResponseAny(data, links...)
	if err != nil {
		zap.L().Error("failed to create mcp response", zap.String("tool", "listMigrationPlans"), zap.Error(err))
		return nil, nil, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: mcpResponse}}}, nil, nil
}

// getMigrationPlanStatus returns the per-VM pipeline (timeline) of a Plan's latest Migration.
func (t *Tools) getMigrationPlanStatus(ctx context.Context, toolReq *mcp.CallToolRequest, params getMigrationPlanStatusParams) (*mcp.CallToolResult, any, error) {
	zap.L().Debug("getMigrationPlanStatus called",
		zap.String("cluster", params.Cluster), zap.String("namespace", params.Namespace),
		zap.String("name", params.Name), zap.String("vm", params.VM))
	if err := requireParams("namespace", params.Namespace, "name", params.Name); err != nil {
		return nil, nil, err
	}
	token := middleware.Token(ctx)

	plan, err := t.client.GetResource(ctx, client.GetParams{
		Cluster:   params.Cluster,
		Kind:      "forkliftplan",
		Namespace: params.Namespace,
		Name:      params.Name,
		Token:     token,
	})
	if err != nil {
		zap.L().Error("failed to get migration plan", zap.String("tool", "getMigrationPlanStatus"), zap.Error(err))
		return nil, nil, fmt.Errorf("failed to get migration plan %s/%s: %w", params.Namespace, params.Name, err)
	}

	result := planStatusResult{
		Summary:    summarizePlan(plan),
		Conditions: readConditions(nestedSlice(plan.Object, "status", "conditions")),
	}
	result.Summary.VMs = nil

	// Migrations that ran this plan, newest first. Errors are not fatal: the plan status already
	// carries the VM pipelines of the current migration.
	migrations, err := t.client.GetResources(ctx, client.ListParams{
		Cluster:   params.Cluster,
		Kind:      "forkliftmigration",
		Namespace: params.Namespace,
		Token:     token,
	})
	if err != nil {
		zap.L().Warn("failed to list migrations", zap.String("tool", "getMigrationPlanStatus"), zap.Error(err))
	}
	var ours []*unstructured.Unstructured
	for _, m := range migrations {
		if nestedString(m.Object, "spec", "plan", "name") == plan.GetName() {
			ours = append(ours, m)
		}
	}
	sort.Slice(ours, func(i, j int) bool {
		return ours[i].GetCreationTimestamp().After(ours[j].GetCreationTimestamp().Time)
	})
	for _, m := range ours {
		state := planState(readConditions(nestedSlice(m.Object, "status", "conditions")), false)
		result.Migrations = append(result.Migrations, fmt.Sprintf("%s (%s, created %s)", m.GetName(), state,
			m.GetCreationTimestamp().UTC().Format("2006-01-02T15:04:05Z")))
	}
	if len(ours) > 0 {
		result.Cutover = nestedString(ours[0].Object, "spec", "cutover")
	}

	// VM pipelines: prefer the plan's view of the current migration, fall back to the latest Migration.
	vmStatuses := nestedSlice(plan.Object, "status", "migration", "vms")
	if len(vmStatuses) == 0 && len(ours) > 0 {
		vmStatuses = nestedSlice(ours[0].Object, "status", "vms")
	}
	filter := strings.ToLower(strings.TrimSpace(params.VM))
	for _, vm := range vmStatuses {
		if filter != "" && !vmMatches(vm, filter) {
			continue
		}
		result.VMs = append(result.VMs, buildVMPipeline(vm))
	}
	if filter != "" && len(result.VMs) == 0 {
		return nil, nil, fmt.Errorf("VM %q not found in the current migration of plan %s/%s", params.VM, params.Namespace, params.Name)
	}
	if len(vmStatuses) == 0 {
		// Not started yet: list the VMs from the spec so the caller can still show them.
		for _, vm := range nestedSlice(plan.Object, "spec", "vms") {
			if filter != "" && !vmMatches(vm, filter) {
				continue
			}
			result.VMs = append(result.VMs, vmPipeline{planVMSummary: planVMSummary{
				ID: nestedString(vm, "id"), Name: nestedString(vm, "name"), State: stagePending,
			}})
		}
	}
	result.Hints = planHints(result)

	mcpResponse, err := response.CreateMcpResponseAny(result, uiContext(plan, params.Cluster, steveTypeForkliftPlan))
	if err != nil {
		zap.L().Error("failed to create mcp response", zap.String("tool", "getMigrationPlanStatus"), zap.Error(err))
		return nil, nil, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: mcpResponse}}}, nil, nil
}

// vmMatches reports whether a plan VM entry matches the (lower-case) VM name or ID.
func vmMatches(vm map[string]any, filter string) bool {
	for _, f := range []string{"id", "name", "newName", "targetName"} {
		if strings.ToLower(nestedString(vm, f)) == filter {
			return true
		}
	}
	return false
}

// summarizePlan converts a Plan into the compact summary.
func summarizePlan(p *unstructured.Unstructured) planSummary {
	conds := readConditions(nestedSlice(p.Object, "status", "conditions"))
	s := planSummary{
		Name:            p.GetName(),
		Namespace:       p.GetNamespace(),
		State:           planState(conds, nestedBool(p.Object, "spec", "archived")),
		Type:            planType(p),
		SourceProvider:  nestedString(p.Object, "spec", "provider", "source", "name"),
		TargetNamespace: nestedString(p.Object, "spec", "targetNamespace"),
		NetworkMap:      nestedString(p.Object, "spec", "map", "network", "name"),
		StorageMap:      nestedString(p.Object, "spec", "map", "storage", "name"),
		VMCount:         len(nestedSlice(p.Object, "spec", "vms")),
		Started:         nestedString(p.Object, "status", "migration", "started"),
		Completed:       nestedString(p.Object, "status", "migration", "completed"),
	}
	if s.TargetNamespace == "" {
		s.TargetNamespace = p.GetNamespace()
	}
	if ts := p.GetCreationTimestamp(); !ts.IsZero() {
		s.Created = ts.UTC().Format("2006-01-02T15:04:05Z")
	}
	s.Duration = durationBetween(s.Started, s.Completed, s.State == "Running")
	for _, c := range conds {
		if strings.EqualFold(c.Category, "Critical") && strings.EqualFold(c.Status, "True") {
			msg := c.Type
			if c.Message != "" {
				msg += ": " + c.Message
			}
			s.Blockers = append(s.Blockers, msg)
		}
	}
	for _, vm := range nestedSlice(p.Object, "status", "migration", "vms") {
		s.VMs = append(s.VMs, buildVMPipeline(vm).planVMSummary)
	}
	return s
}

// planType returns cold, warm, live or conversion.
func planType(p *unstructured.Unstructured) string {
	if t := nestedString(p.Object, "spec", "type"); t != "" {
		return t
	}
	if nestedBool(p.Object, "spec", "warm") {
		return "warm"
	}
	return "cold"
}

// planState reduces Plan or Migration conditions to a single state.
func planState(conds []condition, archived bool) string {
	switch {
	case archived || findCondition(conds, "Archived") != nil:
		return "Archived"
	case findCondition(conds, "Executing") != nil || findCondition(conds, "Running") != nil:
		return "Running"
	case findCondition(conds, "Succeeded") != nil:
		return "Succeeded"
	case findCondition(conds, "Failed") != nil:
		return "Failed"
	case findCondition(conds, "Canceled") != nil:
		return "Canceled"
	}
	for _, c := range conds {
		if strings.EqualFold(c.Category, "Critical") && strings.EqualFold(c.Status, "True") {
			return "Blocked"
		}
	}
	if findCondition(conds, "Ready") != nil {
		return "Ready"
	}
	return "NotReady"
}

// buildVMPipeline converts one entry of status.migration.vms into a timeline.
func buildVMPipeline(vm map[string]any) vmPipeline {
	conds := readConditions(nestedSlice(vm, "conditions"))
	out := vmPipeline{
		planVMSummary: planVMSummary{
			ID:    nestedString(vm, "id"),
			Name:  nestedString(vm, "name"),
			Phase: nestedString(vm, "phase"),
		},
		NewName:    nestedString(vm, "newName"),
		Started:    nestedString(vm, "started"),
		Completed:  nestedString(vm, "completed"),
		Conditions: conds,
	}

	if reasons := stringSlice(vm, "error", "reasons"); len(reasons) > 0 {
		out.Error = strings.Join(reasons, "; ")
		out.FailedStep = nestedString(vm, "error", "phase")
	}

	for _, st := range nestedSlice(vm, "pipeline") {
		step := pipelineStep{
			Name:        nestedString(st, "name"),
			Description: nestedString(st, "description"),
			Phase:       nestedString(st, "phase"),
			Started:     nestedString(st, "started"),
			Completed:   nestedString(st, "completed"),
			Error:       stringSlice(st, "error", "reasons"),
		}
		if step.Phase == "" {
			step.Phase = stagePending
		}
		if len(step.Error) > 0 {
			step.Phase = stageFailed
			out.FailedStep = step.Name
		}
		running := step.Started != "" && step.Completed == ""
		if running && step.Phase != stageFailed {
			step.Phase = stageRunning
			out.CurrentStep = step.Name
		}
		step.Duration = durationBetween(step.Started, step.Completed, running)
		total, okT := nestedInt64(st, "progress", "total")
		done, _ := nestedInt64(st, "progress", "completed")
		unit := nestedString(st, "annotations", "unit")
		if okT && total > 0 {
			if unit == "MB" {
				step.Progress = fmt.Sprintf("%.1f / %.1f GB", float64(done)/1024, float64(total)/1024)
			} else if total > 1 {
				step.Progress = fmt.Sprintf("%d / %d %s", done, total, unit)
			}
			pct := done * 100 / total
			step.Percent = &pct
		}
		step.Logs = logComponentForStep(step.Name)
		out.Pipeline = append(out.Pipeline, step)
	}

	switch {
	case findCondition(conds, "Succeeded") != nil:
		out.State = "Succeeded"
	case findCondition(conds, "Failed") != nil || out.Error != "":
		out.State = "Failed"
	case findCondition(conds, "Canceled") != nil:
		out.State = "Canceled"
	case out.Completed != "":
		out.State = "Completed"
	case out.Started != "":
		out.State = stageRunning
	default:
		out.State = stagePending
	}
	if out.State != stageRunning {
		out.CurrentStep = ""
	}
	out.Duration = durationBetween(out.Started, out.Completed, out.State == stageRunning)

	if w, found := vm["warm"].(map[string]any); found {
		ws := &warmStatus{NextPrecopyAt: nestedString(w, "nextPrecopyAt")}
		ws.Successes, _ = nestedInt64(w, "successes")
		ws.Failures, _ = nestedInt64(w, "failures")
		pre := nestedSlice(w, "precopies")
		ws.Precopies = len(pre)
		if len(pre) > 0 {
			last := pre[len(pre)-1]
			ws.LastPrecopy = fmt.Sprintf("%s -> %s", nestedString(last, "start"), nestedString(last, "end"))
		}
		out.Warm = ws
	}
	return out
}

// logComponentForStep tells which getMigrationLogs component explains a step.
func logComponentForStep(step string) string {
	switch step {
	case stepImageConversion, stepDiskTransferV2v, stepPreflight:
		return "conversion"
	case stepDiskTransfer, stepDiskAllocation, stepCutover:
		return "importer"
	case "":
		return ""
	default:
		return "controller"
	}
}

// stringSlice returns the []string at the given path.
func stringSlice(obj map[string]any, fields ...string) []string {
	v, _, _ := unstructured.NestedStringSlice(obj, fields...)
	return v
}

// planHints adds troubleshooting hints from upstream behavior and lab experience.
func planHints(r planStatusResult) []string {
	var hints []string
	if len(r.Summary.Blockers) > 0 {
		hints = append(hints, "The plan has critical conditions and will not start until they are fixed (for example unmapped networks or storage, a VM not found in the provider inventory, a MAC conflict with an existing VM, or a target VM that already exists).")
	}
	if r.Summary.State == "Ready" && len(r.Migrations) == 0 {
		hints = append(hints, "The plan is ready but has never been started. A migration starts when a Migration resource referencing the plan is created (the UI Start button).")
	}
	for _, vm := range r.VMs {
		switch {
		case vm.FailedStep != "":
			hints = append(hints, fmt.Sprintf("VM %s failed in step %s: read the %s logs with getMigrationLogs (component=%s). A failed plan is retried by starting a new migration.",
				vm.Name, vm.FailedStep, logComponentForStep(vm.FailedStep), logComponentForStep(vm.FailedStep)))
		case vm.CurrentStep == stepImageConversion:
			hints = append(hints, fmt.Sprintf("VM %s is in guest conversion (virt-v2v). The conversion logs show progress markers such as 'Inspecting the source' and 'Copying disk'.", vm.Name))
		}
		if vm.Warm != nil && vm.State == stageRunning && r.Cutover == "" {
			hints = append(hints, fmt.Sprintf("VM %s is a warm migration copying incremental changes; the final cutover happens only after a cutover time is set on the migration.", vm.Name))
		}
	}
	return hints
}
