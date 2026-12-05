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

// Import status values written by the vm-import-controller into status.importStatus
// (github.com/harvester/vm-import-controller pkg/apis/migration.harvesterhci.io/v1beta1/virtualmachines.go).
const (
	importStatusNew            = ""
	importStatusValid          = "virtualMachineImportValid"
	importStatusInvalid        = "virtualMachineImportInvalid"
	importStatusSourceReady    = "sourceReady"
	importStatusDisksExported  = "disksExported"
	importStatusImagesSubmit   = "diskImageSubmitted"
	importStatusImagesReady    = "diskImagesReady"
	importStatusImagesFailed   = "diskImageFailed"
	importStatusVMCreated      = "virtualMachineCreated"
	importStatusVMRunning      = "virtualMachineRunning"
	importStatusMigrationError = "VMMigrationFailed"

	importCondShutdownGuest = "VMShutdownGuest"
	importCondPoweringOff   = "VMPoweringOff"
	importCondPoweredOff    = "VMPoweredOff"
	importCondExported      = "VMExported"
	importCondExportFailed  = "VMExportFailed"
	diskCondImageSubmitted  = "VirtualMachineImageSubmitted"
	diskCondImageReady      = "VirtualMachineImageReady"
	diskCondImageFailed     = "VirtualMachineImageFailed"
)

// importStatusOrder ranks the forward progress of an import; failure states are handled separately.
var importStatusOrder = map[string]int{
	importStatusNew:           0,
	importStatusValid:         1,
	importStatusSourceReady:   2,
	importStatusDisksExported: 3,
	importStatusImagesSubmit:  4,
	importStatusImagesFailed:  4,
	importStatusImagesReady:   5,
	importStatusVMCreated:     6,
	importStatusVMRunning:     7,
}

// Stage phases reported to the LLM.
const (
	stagePending   = "Pending"
	stageRunning   = "Running"
	stageCompleted = "Completed"
	stageFailed    = "Failed"
	stageRetrying  = "Retrying"
)

type listVirtualMachineImportsParams struct {
	Cluster   string `json:"cluster" jsonschema:"the name or ID of the Harvester cluster to query"`
	Namespace string `json:"namespace,omitempty" jsonschema:"the namespace to filter imports; omit to list imports across all namespaces"`
}

type getVirtualMachineImportStatusParams struct {
	Cluster   string `json:"cluster" jsonschema:"the name or ID of the Harvester cluster to query"`
	Namespace string `json:"namespace" jsonschema:"the namespace of the VirtualMachineImport"`
	Name      string `json:"name" jsonschema:"the name of the VirtualMachineImport"`
}

// importSummary is the compact view of a VirtualMachineImport returned by listVirtualMachineImports.
type importSummary struct {
	Name             string `json:"name"`
	Namespace        string `json:"namespace"`
	SourceKind       string `json:"sourceKind"`
	SourceName       string `json:"sourceName"`
	SourceVM         string `json:"sourceVirtualMachine"`
	ImportedVM       string `json:"importedVirtualMachine,omitempty"`
	Status           string `json:"importStatus"`
	State            string `json:"state"`
	CurrentStage     string `json:"currentStage,omitempty"`
	Disks            int    `json:"disks"`
	Created          string `json:"created,omitempty"`
	Error            string `json:"error,omitempty"`
	StorageClass     string `json:"storageClass,omitempty"`
	ForcePowerOff    bool   `json:"forcePowerOff,omitempty"`
	SkipPreflight    bool   `json:"skipPreflightChecks,omitempty"`
	NetworkMappings  int    `json:"networkMappings"`
	GracefulShutdown int64  `json:"gracefulShutdownTimeoutSeconds,omitempty"`
}

// importStage is one row of the import timeline.
type importStage struct {
	Name      string `json:"name"`
	Phase     string `json:"phase"`
	Started   string `json:"started,omitempty"`
	Completed string `json:"completed,omitempty"`
	Duration  string `json:"duration,omitempty"`
	Progress  string `json:"progress,omitempty"`
	Detail    string `json:"detail,omitempty"`
}

// importDisk describes one source disk and the Harvester image created from it.
type importDisk struct {
	Name          string      `json:"name"`
	SizeBytes     int64       `json:"sizeBytes,omitempty"`
	BusType       string      `json:"busType,omitempty"`
	Image         string      `json:"image,omitempty"`
	ImageProgress *int64      `json:"imageProgressPercent,omitempty"`
	ImageBackend  string      `json:"imageBackend,omitempty"`
	StorageClass  string      `json:"storageClass,omitempty"`
	Conditions    []condition `json:"conditions,omitempty"`
	ImageMessages []string    `json:"imageMessages,omitempty"`
}

// importStatusResult is returned by getVirtualMachineImportStatus.
type importStatusResult struct {
	Summary        importSummary  `json:"summary"`
	Stages         []importStage  `json:"stages"`
	Disks          []importDisk   `json:"disks,omitempty"`
	Conditions     []condition    `json:"conditions,omitempty"`
	Source         map[string]any `json:"source,omitempty"`
	ImportedVM     map[string]any `json:"importedVirtualMachine,omitempty"`
	Hints          []string       `json:"hints,omitempty"`
	TotalDuration  string         `json:"totalDuration,omitempty"`
	ControllerLogs string         `json:"controllerLogs"`
}

// listVirtualMachineImports lists the VirtualMachineImport resources of the vm-import-controller addon
// and returns a compact summary of each import.
func (t *Tools) listVirtualMachineImports(ctx context.Context, toolReq *mcp.CallToolRequest, params listVirtualMachineImportsParams) (*mcp.CallToolResult, any, error) {
	zap.L().Debug("listVirtualMachineImports called", zap.String("cluster", params.Cluster), zap.String("namespace", params.Namespace))

	imports, err := t.client.GetResources(ctx, client.ListParams{
		Cluster:   params.Cluster,
		Kind:      "virtualmachineimport",
		Namespace: params.Namespace,
		Token:     middleware.Token(ctx),
	})
	if err != nil {
		zap.L().Error("failed to list virtual machine imports", zap.String("tool", "listVirtualMachineImports"), zap.Error(err))
		return nil, nil, fmt.Errorf("failed to list VirtualMachineImports (is the vm-import-controller add-on enabled?): %w", err)
	}

	summaries := make([]importSummary, 0, len(imports))
	links := make([]response.UIContext, 0, len(imports))
	for _, obj := range imports {
		summaries = append(summaries, summarizeImport(obj))
		links = append(links, uiContext(obj, params.Cluster, steveTypeVirtualMachineImport))
	}
	sort.Slice(summaries, func(i, j int) bool { return summaries[i].Created > summaries[j].Created })

	var data any = summaries
	if len(summaries) == 0 {
		data = "no VirtualMachineImports found"
	}
	mcpResponse, err := response.CreateMcpResponseAny(data, links...)
	if err != nil {
		zap.L().Error("failed to create mcp response", zap.String("tool", "listVirtualMachineImports"), zap.Error(err))
		return nil, nil, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: mcpResponse}}}, nil, nil
}

// getVirtualMachineImportStatus returns the timeline of one VirtualMachineImport, the per-disk image
// progress, the source readiness and the state of the imported VM.
func (t *Tools) getVirtualMachineImportStatus(ctx context.Context, toolReq *mcp.CallToolRequest, params getVirtualMachineImportStatusParams) (*mcp.CallToolResult, any, error) {
	zap.L().Debug("getVirtualMachineImportStatus called",
		zap.String("cluster", params.Cluster), zap.String("namespace", params.Namespace), zap.String("name", params.Name))
	if err := requireParams("namespace", params.Namespace, "name", params.Name); err != nil {
		return nil, nil, err
	}
	token := middleware.Token(ctx)

	obj, err := t.client.GetResource(ctx, client.GetParams{
		Cluster:   params.Cluster,
		Kind:      "virtualmachineimport",
		Namespace: params.Namespace,
		Name:      params.Name,
		Token:     token,
	})
	if err != nil {
		zap.L().Error("failed to get virtual machine import", zap.String("tool", "getVirtualMachineImportStatus"), zap.Error(err))
		return nil, nil, fmt.Errorf("failed to get VirtualMachineImport %s/%s: %w", params.Namespace, params.Name, err)
	}

	result := importStatusResult{
		Summary:        summarizeImport(obj),
		Conditions:     readConditions(nestedSlice(obj.Object, "status", "importConditions")),
		ControllerLogs: "call getMigrationLogs with source=import to read the vm-import-controller log lines for this import",
	}

	// Disks and the Harvester VirtualMachineImages created from them.
	for _, d := range nestedSlice(obj.Object, "status", "diskImportStatus") {
		size, _ := nestedInt64(d, "diskSize")
		disk := importDisk{
			Name:       nestedString(d, "diskName"),
			SizeBytes:  size,
			BusType:    nestedString(d, "busType"),
			Image:      nestedString(d, "VirtualMachineImage"),
			Conditions: readConditions(nestedSlice(d, "diskConditions")),
		}
		if disk.Image != "" {
			img, err := t.client.GetResource(ctx, client.GetParams{
				Cluster:   params.Cluster,
				Kind:      "virtualmachineimage",
				Namespace: params.Namespace,
				Name:      disk.Image,
				Token:     token,
			})
			if err != nil {
				zap.L().Warn("failed to get virtual machine image", zap.String("image", disk.Image), zap.Error(err))
			} else {
				if p, ok := nestedInt64(img.Object, "status", "progress"); ok {
					disk.ImageProgress = &p
				}
				disk.ImageBackend = nestedString(img.Object, "spec", "backend")
				disk.StorageClass = nestedString(img.Object, "status", "storageClassName")
				for _, c := range readConditions(nestedSlice(img.Object, "status", "conditions")) {
					if c.Message != "" {
						disk.ImageMessages = append(disk.ImageMessages, fmt.Sprintf("%s=%s: %s", c.Type, c.Status, c.Message))
					}
				}
			}
		}
		result.Disks = append(result.Disks, disk)
	}

	// Source cluster readiness.
	srcKind := strings.ToLower(nestedString(obj.Object, "spec", "sourceCluster", "kind"))
	srcName := nestedString(obj.Object, "spec", "sourceCluster", "name")
	srcNamespace := nestedString(obj.Object, "spec", "sourceCluster", "namespace")
	sourceReady := true
	if srcKind != "" && srcName != "" {
		src, err := t.client.GetResource(ctx, client.GetParams{
			Cluster:   params.Cluster,
			Kind:      srcKind,
			Namespace: srcNamespace,
			Name:      srcName,
			Token:     token,
		})
		if err != nil {
			result.Source = map[string]any{"kind": srcKind, "name": srcName, "error": err.Error()}
			sourceReady = false
		} else {
			status := nestedString(src.Object, "status", "status")
			sourceReady = status == "clusterReady"
			result.Source = map[string]any{
				"kind":       src.GetKind(),
				"name":       src.GetName(),
				"namespace":  src.GetNamespace(),
				"status":     status,
				"conditions": readConditions(nestedSlice(src.Object, "status", "conditions")),
			}
		}
	}

	// Imported VirtualMachine, if it was created.
	var vmCreated string
	if vmName := result.Summary.ImportedVM; vmName != "" && importStatusOrder[result.Summary.Status] >= importStatusOrder[importStatusVMCreated] {
		vm, err := t.client.GetResource(ctx, client.GetParams{
			Cluster:   params.Cluster,
			Kind:      "virtualmachine",
			Namespace: params.Namespace,
			Name:      vmName,
			Token:     token,
		})
		if err == nil {
			vmCreated = vm.GetCreationTimestamp().UTC().Format("2006-01-02T15:04:05Z")
			result.ImportedVM = map[string]any{
				"name":            vm.GetName(),
				"printableStatus": nestedString(vm.Object, "status", "printableStatus"),
				"ready":           nestedBool(vm.Object, "status", "ready"),
				"created":         vmCreated,
				"conditions":      readConditions(nestedSlice(vm.Object, "status", "conditions")),
			}
		}
	}

	result.Stages = buildImportStages(obj, result.Conditions, result.Disks, vmCreated)
	result.Hints = importHints(result.Summary, result.Conditions, result.Disks, sourceReady)
	created := obj.GetCreationTimestamp()
	if !created.IsZero() {
		end := ""
		running := true
		switch result.Summary.State {
		case stageCompleted:
			// The last stage has no timestamp of its own; use the VM creation time when available.
			end, running = vmCreated, false
		case stageFailed:
			running = false
		}
		result.TotalDuration = durationBetween(created.UTC().Format("2006-01-02T15:04:05Z"), end, running)
	}

	mcpResponse, err := response.CreateMcpResponseAny(result, uiContext(obj, params.Cluster, steveTypeVirtualMachineImport))
	if err != nil {
		zap.L().Error("failed to create mcp response", zap.String("tool", "getVirtualMachineImportStatus"), zap.Error(err))
		return nil, nil, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: mcpResponse}}}, nil, nil
}

// summarizeImport converts a VirtualMachineImport into the compact summary.
func summarizeImport(obj *unstructured.Unstructured) importSummary {
	status := nestedString(obj.Object, "status", "importStatus")
	grace, _ := nestedInt64(obj.Object, "spec", "gracefulShutdownTimeoutSeconds")
	s := importSummary{
		Name:             obj.GetName(),
		Namespace:        obj.GetNamespace(),
		SourceKind:       nestedString(obj.Object, "spec", "sourceCluster", "kind"),
		SourceName:       nestedString(obj.Object, "spec", "sourceCluster", "name"),
		SourceVM:         nestedString(obj.Object, "spec", "virtualMachineName"),
		ImportedVM:       nestedString(obj.Object, "status", "importedVirtualMachineName"),
		Status:           status,
		Disks:            len(nestedSlice(obj.Object, "status", "diskImportStatus")),
		StorageClass:     nestedString(obj.Object, "spec", "storageClass"),
		ForcePowerOff:    nestedBool(obj.Object, "spec", "forcePowerOff"),
		SkipPreflight:    nestedBool(obj.Object, "spec", "skipPreflightChecks"),
		NetworkMappings:  len(nestedSlice(obj.Object, "spec", "networkMapping")),
		GracefulShutdown: grace,
	}
	if ts := obj.GetCreationTimestamp(); !ts.IsZero() {
		s.Created = ts.UTC().Format("2006-01-02T15:04:05Z")
	}

	conds := readConditions(nestedSlice(obj.Object, "status", "importConditions"))
	switch status {
	case importStatusVMRunning:
		s.State = stageCompleted
	case importStatusInvalid:
		s.State = stageFailed
		s.CurrentStage = "Preflight checks"
		s.Error = "the import spec or the source failed validation; the reason is only in the vm-import-controller log"
	case importStatusMigrationError:
		s.State = stageFailed
		s.CurrentStage = "Export disks"
		if c := findCondition(conds, importCondExportFailed); c != nil {
			s.Error = c.Message
		} else {
			s.CurrentStage = "Connect to source"
			s.Error = "the controller could not connect to the source (check the source credentials secret and endpoint)"
		}
	case importStatusImagesFailed:
		s.State = stageRetrying
		s.CurrentStage = "Import disk images"
	default:
		s.State = stageRunning
		s.CurrentStage = currentImportStage(status, conds)
	}
	return s
}

// currentImportStage names the stage an in-progress import is in.
func currentImportStage(status string, conds []condition) string {
	switch status {
	case importStatusNew:
		return "Preflight checks"
	case importStatusValid:
		return "Sanitize import spec"
	case importStatusSourceReady:
		if findCondition(conds, importCondPoweredOff) == nil {
			return "Shut down source VM"
		}
		return "Export disks"
	case importStatusDisksExported:
		return "Create disk images"
	case importStatusImagesSubmit:
		return "Import disk images"
	case importStatusImagesReady:
		return "Create virtual machine"
	case importStatusVMCreated:
		return "Wait for virtual machine to run"
	}
	return status
}

// buildImportStages derives the import timeline from status.importStatus, the import conditions and
// the per-disk conditions. Stage boundaries follow OnVirtualMachineChange in the vm-import-controller.
func buildImportStages(obj *unstructured.Unstructured, conds []condition, disks []importDisk, vmCreated string) []importStage {
	status := nestedString(obj.Object, "status", "importStatus")
	rank, known := importStatusOrder[status]
	failed := status == importStatusInvalid || status == importStatusMigrationError
	created := ""
	if ts := obj.GetCreationTimestamp(); !ts.IsZero() {
		created = ts.UTC().Format("2006-01-02T15:04:05Z")
	}

	condTime := func(condType string) string {
		if c := findCondition(conds, condType); c != nil {
			return c.Time
		}
		return ""
	}
	shutdownStart := condTime(importCondShutdownGuest)
	if t := condTime(importCondPoweringOff); t != "" && (shutdownStart == "" || t < shutdownStart) {
		shutdownStart = t
	}
	poweredOff := condTime(importCondPoweredOff)
	exported := condTime(importCondExported)
	exportFailed := findCondition(conds, importCondExportFailed)

	// Image import window: first submission to last ready.
	var submitted, ready string
	allReady := len(disks) > 0
	var progress []string
	for _, d := range disks {
		for _, c := range d.Conditions {
			if !strings.EqualFold(c.Status, "True") {
				continue
			}
			switch c.Type {
			case diskCondImageSubmitted:
				if submitted == "" || c.Time < submitted {
					submitted = c.Time
				}
			case diskCondImageReady:
				if c.Time > ready {
					ready = c.Time
				}
			}
		}
		if findCondition(d.Conditions, diskCondImageReady) == nil {
			allReady = false
		}
		if d.ImageProgress != nil {
			progress = append(progress, fmt.Sprintf("%s %d%%", d.Name, *d.ImageProgress))
		}
	}
	if !allReady {
		ready = ""
	}

	phaseFor := func(stageRank int) string {
		switch {
		case rank > stageRank:
			return stageCompleted
		case rank == stageRank:
			return stageRunning
		default:
			return stagePending
		}
	}

	stages := []importStage{
		{Name: "Preflight checks", Phase: phaseFor(0), Started: created, Detail: "source ready, storage class and destination networks exist, source networks exist, VMware Tools running (unless forcePowerOff)"},
		{Name: "Sanitize import spec", Phase: phaseFor(1), Detail: "derives a DNS-1123 name for the new VM"},
		{Name: "Shut down source VM", Started: shutdownStart, Completed: poweredOff},
		{Name: "Export disks", Started: poweredOff, Completed: exported, Detail: "downloads each source disk into the controller pod scratch space and converts it to RAW with qemu-img"},
		{Name: "Import disk images", Phase: phaseFor(4), Started: submitted, Completed: ready, Progress: strings.Join(progress, ", "), Detail: "Harvester VirtualMachineImages download the RAW disks from the controller"},
		{Name: "Create virtual machine", Phase: phaseFor(5), Completed: vmCreated},
		{Name: "Wait for virtual machine to run", Phase: phaseFor(6), Started: vmCreated, Detail: "checked every 2 minutes"},
	}

	// Stages 2 and 3 share importStatus=sourceReady and are split by conditions.
	switch {
	case rank > 2:
		stages[2].Phase, stages[3].Phase = stageCompleted, stageCompleted
	case rank == 2 && poweredOff == "":
		stages[2].Phase, stages[3].Phase = stageRunning, stagePending
	case rank == 2:
		stages[2].Phase, stages[3].Phase = stageCompleted, stageRunning
	default:
		stages[2].Phase, stages[3].Phase = stagePending, stagePending
	}
	if status == importStatusDisksExported {
		stages[4].Phase = stageRunning
	}
	if status == importStatusImagesFailed {
		stages[4].Phase = stageRetrying
	}

	if failed {
		for i := range stages {
			stages[i].Phase = stagePending
		}
		switch {
		case status == importStatusInvalid:
			stages[0].Phase = stageFailed
		case exportFailed != nil:
			stages[0].Phase, stages[1].Phase, stages[2].Phase = stageCompleted, stageCompleted, stageCompleted
			stages[3].Phase = stageFailed
			stages[3].Completed = exportFailed.Time
			stages[3].Detail = exportFailed.Message
		default:
			// ErrGenerateSourceInterface: source or credentials could not be loaded.
			stages[0].Phase = stageCompleted
			stages[1].Phase = stageFailed
			stages[1].Detail = "could not connect to the source cluster"
		}
	}
	if !known && !failed {
		stages[0].Detail = fmt.Sprintf("unknown import status %q", status)
	}

	for i := range stages {
		s := &stages[i]
		s.Duration = durationBetween(s.Started, s.Completed, s.Phase == stageRunning || s.Phase == stageRetrying)
	}
	return stages
}

// importHints returns troubleshooting hints derived from upstream controller behavior.
func importHints(s importSummary, conds []condition, disks []importDisk, sourceReady bool) []string {
	var hints []string
	if !sourceReady {
		hints = append(hints, "The source is not ready (status clusterReady missing). The import waits in preflight checks until the source connects; check the source endpoint, datacenter and credentials secret.")
	}
	switch s.Status {
	case importStatusInvalid:
		hints = append(hints, "The import stopped for good. The reason (for example a missing destination network, an unknown source network, VMware Tools not running, or an invalid VM name) is written only to the vm-import-controller log: read it with getMigrationLogs. Fix the cause, then delete and re-create the import.")
	case importStatusImagesFailed:
		hints = append(hints, "At least one disk image failed to import. The controller deletes the failed image and retries; check the image messages and the storage class.")
	case importStatusSourceReady:
		if findCondition(conds, importCondShutdownGuest) != nil && findCondition(conds, importCondPoweredOff) == nil && !s.ForcePowerOff {
			hints = append(hints, fmt.Sprintf("The source VM is being shut down from the guest OS. After %d seconds the controller forces a power off.", gracefulOrDefault(s.GracefulShutdown)))
		}
		if findCondition(conds, importCondPoweredOff) != nil {
			hints = append(hints, "Disks are exported inside the controller pod (no progress counter). Large disks take time and need enough scratch space in the controller pod's /tmp volume.")
		}
	case importStatusVMCreated:
		hints = append(hints, "The VM was created but is not ready yet. Check the VM status for scheduling or boot problems.")
	}
	for _, d := range disks {
		if findCondition(d.Conditions, diskCondImageFailed) != nil {
			hints = append(hints, fmt.Sprintf("Disk %s: image %s failed to import.", d.Name, d.Image))
		}
	}
	return hints
}

func gracefulOrDefault(v int64) int64 {
	if v <= 0 {
		return 60
	}
	return v
}
