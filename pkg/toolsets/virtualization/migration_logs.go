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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	migrationSourceForklift = "forklift"
	migrationSourceImport   = "import"

	componentAuto       = "auto"
	componentController = "controller"
	componentConversion = "conversion"
	componentImporter   = "importer"
	componentPopulator  = "populator"

	defaultForkliftNamespace  = "forklift"
	defaultImportNamespace    = "harvester-system"
	forkliftControllerLabels  = "app=forklift,control-plane=controller-manager"
	forkliftControllerMain    = "main"
	importControllerLabels    = "app.kubernetes.io/name=harvester-vm-import-controller"
	importControllerContainer = "harvester-vm-import-controller"

	// Forklift pod labels (github.com/kubev2v/forklift pkg/controller/plan/kubevirt.go).
	labelForkliftApp  = "forklift.app"
	labelForkliftPlan = "plan"
	labelForkliftVMID = "vmID"
	labelCDIApp       = "app"
	cdiAppValue       = "containerized-data-importer"
	annImportPodName  = "cdi.kubevirt.io/storage.import.importPodName"

	defaultTailLines = 300
	maxTailLines     = 2000
	maxReturnedLines = 80
	maxPodsPerKind   = 3
)

type getMigrationLogsParams struct {
	Cluster             string `json:"cluster" jsonschema:"the name or ID of the Harvester cluster to query"`
	Source              string `json:"source" jsonschema:"which import path: 'forklift' for a SUSE VM Migration Toolkit plan, 'import' for a vm-import-controller VirtualMachineImport"`
	Namespace           string `json:"namespace" jsonschema:"the namespace of the Plan (usually 'forklift') or of the VirtualMachineImport"`
	Name                string `json:"name" jsonschema:"the name of the Plan or of the VirtualMachineImport"`
	VM                  string `json:"vm,omitempty" jsonschema:"forklift only: source VM name or ID to narrow the pods to one VM"`
	Component           string `json:"component,omitempty" jsonschema:"auto (default: picks the component of the failed or running step), controller, conversion (virt-v2v), importer (CDI importer) or populator"`
	TailLines           int64  `json:"tailLines,omitempty" jsonschema:"number of log lines to read from the end of each container log (default 300, max 2000)"`
	AllLines            bool   `json:"allLines,omitempty" jsonschema:"return every line instead of only error and warning lines (still capped at 80 lines)"`
	ControllerNamespace string `json:"controllerNamespace,omitempty" jsonschema:"namespace of the controller; defaults to 'forklift' for forklift and 'harvester-system' for import"`
}

// podLog is the filtered log of one pod container plus its state.
type podLog struct {
	Pod        string      `json:"pod"`
	Namespace  string      `json:"namespace"`
	Component  string      `json:"component"`
	Container  string      `json:"container"`
	Phase      string      `json:"phase"`
	Node       string      `json:"node,omitempty"`
	Started    string      `json:"started,omitempty"`
	Restarts   int32       `json:"restarts,omitempty"`
	State      string      `json:"state,omitempty"`
	Message    string      `json:"terminationMessage,omitempty"`
	Log        filteredLog `json:"log"`
	LogError   string      `json:"logError,omitempty"`
	FilteredBy string      `json:"filteredBy,omitempty"`
}

type migrationLogsResult struct {
	Source     string   `json:"source"`
	Name       string   `json:"name"`
	Component  string   `json:"component"`
	Reason     string   `json:"reason,omitempty"`
	Pods       []podLog `json:"pods"`
	Notes      []string `json:"notes,omitempty"`
	ErrorsOnly bool     `json:"errorsOnly"`
}

// podTarget is a pod whose log should be read.
type podTarget struct {
	pod       corev1.Pod
	component string
	container string
	match     string
}

// getMigrationLogs finds the pods that explain a migration stage and returns their filtered logs.
func (t *Tools) getMigrationLogs(ctx context.Context, toolReq *mcp.CallToolRequest, params getMigrationLogsParams) (*mcp.CallToolResult, any, error) {
	zap.L().Debug("getMigrationLogs called",
		zap.String("cluster", params.Cluster), zap.String("source", params.Source),
		zap.String("namespace", params.Namespace), zap.String("name", params.Name),
		zap.String("vm", params.VM), zap.String("component", params.Component))
	if err := requireParams("source", params.Source, "namespace", params.Namespace, "name", params.Name); err != nil {
		return nil, nil, err
	}
	source := strings.ToLower(params.Source)
	if source != migrationSourceForklift && source != migrationSourceImport {
		return nil, nil, fmt.Errorf("parameter \"source\" must be %q or %q", migrationSourceForklift, migrationSourceImport)
	}
	component := strings.ToLower(params.Component)
	if component == "" {
		component = componentAuto
	}
	switch component {
	case componentAuto, componentController, componentConversion, componentImporter, componentPopulator:
	default:
		return nil, nil, fmt.Errorf("unknown component %q", params.Component)
	}
	tail := params.TailLines
	if tail <= 0 {
		tail = defaultTailLines
	}
	if tail > maxTailLines {
		tail = maxTailLines
	}

	token := middleware.Token(ctx)
	clientset, err := t.client.CreateClientSet(ctx, token, params.Cluster)
	if err != nil {
		zap.L().Error("failed to create clientset", zap.String("tool", "getMigrationLogs"), zap.Error(err))
		return nil, nil, err
	}

	result := migrationLogsResult{Source: source, Name: params.Name, ErrorsOnly: !params.AllLines}
	var targets []podTarget
	if source == migrationSourceForklift {
		targets, err = t.forkliftLogTargets(ctx, clientset, params, component, &result)
	} else {
		targets, err = t.importLogTargets(ctx, clientset, params, component, &result)
	}
	if err != nil {
		zap.L().Error("failed to find migration pods", zap.String("tool", "getMigrationLogs"), zap.Error(err))
		return nil, nil, err
	}

	for _, target := range targets {
		result.Pods = append(result.Pods, readPodLog(ctx, clientset, target, tail, !params.AllLines))
	}
	if len(result.Pods) == 0 {
		result.Notes = append(result.Notes, fmt.Sprintf("no %s pods found; they may have been cleaned up after the migration finished", result.Component))
	}

	mcpResponse, err := response.CreateMcpResponseAny(result)
	if err != nil {
		zap.L().Error("failed to create mcp response", zap.String("tool", "getMigrationLogs"), zap.Error(err))
		return nil, nil, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: mcpResponse}}}, nil, nil
}

// forkliftLogTargets resolves the Plan, the VM and the component, then lists the matching pods.
func (t *Tools) forkliftLogTargets(ctx context.Context, cs kubernetes.Interface, params getMigrationLogsParams, component string, result *migrationLogsResult) ([]podTarget, error) {
	plan, err := t.client.GetResource(ctx, client.GetParams{
		Cluster:   params.Cluster,
		Kind:      "forkliftplan",
		Namespace: params.Namespace,
		Name:      params.Name,
		Token:     middleware.Token(ctx),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get migration plan %s/%s: %w", params.Namespace, params.Name, err)
	}
	targetNS := nestedString(plan.Object, "spec", "targetNamespace")
	if targetNS == "" {
		targetNS = plan.GetNamespace()
	}

	// Resolve the VM ID and, for auto, the step that needs explaining.
	filter := strings.ToLower(strings.TrimSpace(params.VM))
	vmID := ""
	var vmPipelines []vmPipeline
	for _, vm := range nestedSlice(plan.Object, "status", "migration", "vms") {
		if filter != "" && !vmMatches(vm, filter) {
			continue
		}
		vmPipelines = append(vmPipelines, buildVMPipeline(vm))
	}
	if filter != "" {
		if len(vmPipelines) > 0 {
			vmID = vmPipelines[0].ID
		} else {
			for _, vm := range nestedSlice(plan.Object, "spec", "vms") {
				if vmMatches(vm, filter) {
					vmID = nestedString(vm, "id")
					break
				}
			}
		}
		if vmID == "" {
			return nil, fmt.Errorf("VM %q not found in plan %s/%s", params.VM, params.Namespace, params.Name)
		}
	}

	if component == componentAuto {
		component, result.Reason = autoComponent(vmPipelines)
	}
	result.Component = component

	if component == componentController {
		ns := params.ControllerNamespace
		if ns == "" {
			ns = defaultForkliftNamespace
		}
		pods, err := listPods(ctx, cs, ns, forkliftControllerLabels)
		if err != nil {
			return nil, err
		}
		var out []podTarget
		for _, p := range newestFirst(pods, 1) {
			out = append(out, podTarget{pod: p, component: componentController, container: forkliftControllerMain, match: plan.GetName()})
		}
		return out, nil
	}

	selector := labelForkliftPlan + "=" + string(plan.GetUID())
	if vmID != "" {
		selector += "," + labelForkliftVMID + "=" + vmID
	}
	pods, err := listPods(ctx, cs, targetNS, selector)
	if err != nil {
		return nil, err
	}

	var conversion, importer, populator []corev1.Pod
	for _, p := range pods {
		switch podComponent(p) {
		case componentConversion:
			conversion = append(conversion, p)
		case componentImporter:
			importer = append(importer, p)
		case componentPopulator:
			populator = append(populator, p)
		}
	}

	var out []podTarget
	switch component {
	case componentConversion:
		for _, p := range newestFirst(conversion, maxPodsPerKind) {
			out = append(out, podTarget{pod: p, component: componentConversion, container: "virt-v2v"})
		}
	case componentPopulator:
		for _, p := range newestFirst(populator, maxPodsPerKind) {
			out = append(out, podTarget{pod: p, component: componentPopulator})
		}
	case componentImporter:
		// CDI importer pods do not always carry the plan labels; resolve them from the plan's PVCs.
		seen := map[string]bool{}
		for _, p := range importer {
			seen[p.Name] = true
		}
		pvcs, err := cs.CoreV1().PersistentVolumeClaims(targetNS).List(ctx, metav1.ListOptions{LabelSelector: selector})
		if err != nil {
			zap.L().Warn("failed to list migration PVCs", zap.Error(err))
		} else {
			for _, pvc := range pvcs.Items {
				name := pvc.Annotations[annImportPodName]
				if name == "" || seen[name] {
					continue
				}
				pod, err := cs.CoreV1().Pods(targetNS).Get(ctx, name, metav1.GetOptions{})
				if err == nil {
					importer = append(importer, *pod)
					seen[name] = true
				}
			}
		}
		for _, p := range newestFirst(importer, maxPodsPerKind) {
			out = append(out, podTarget{pod: p, component: componentImporter})
		}
		// Populator pods do the same job when the storage uses volume populators.
		for _, p := range newestFirst(populator, maxPodsPerKind) {
			out = append(out, podTarget{pod: p, component: componentPopulator})
		}
	}
	return out, nil
}

// autoComponent picks the component that explains the failed (or else running) step.
func autoComponent(vms []vmPipeline) (string, string) {
	for _, vm := range vms {
		if vm.FailedStep != "" {
			return logComponentForStep(vm.FailedStep), fmt.Sprintf("VM %s failed in step %s", vm.Name, vm.FailedStep)
		}
	}
	for _, vm := range vms {
		if vm.CurrentStep != "" {
			return logComponentForStep(vm.CurrentStep), fmt.Sprintf("VM %s is running step %s", vm.Name, vm.CurrentStep)
		}
	}
	return componentController, "no failed or running step found"
}

// importLogTargets returns the vm-import-controller pod (filtered by import name) and, for the importer
// component, the CDI importer pods of the import's disk images.
func (t *Tools) importLogTargets(ctx context.Context, cs kubernetes.Interface, params getMigrationLogsParams, component string, result *migrationLogsResult) ([]podTarget, error) {
	imp, err := t.client.GetResource(ctx, client.GetParams{
		Cluster:   params.Cluster,
		Kind:      "virtualmachineimport",
		Namespace: params.Namespace,
		Name:      params.Name,
		Token:     middleware.Token(ctx),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get VirtualMachineImport %s/%s: %w", params.Namespace, params.Name, err)
	}
	status := nestedString(imp.Object, "status", "importStatus")

	if component == componentAuto {
		if status == importStatusImagesSubmit || status == importStatusImagesFailed {
			component, result.Reason = componentImporter, "disk images are importing or failed"
		} else {
			component, result.Reason = componentController, "the vm-import-controller runs preflight checks, shutdown, disk export and VM creation"
		}
	}
	result.Component = component

	switch component {
	case componentController:
		ns := params.ControllerNamespace
		if ns == "" {
			ns = defaultImportNamespace
		}
		pods, err := listPods(ctx, cs, ns, importControllerLabels)
		if err != nil {
			return nil, err
		}
		var out []podTarget
		for _, p := range newestFirst(pods, 1) {
			out = append(out, podTarget{pod: p, component: componentController, container: importControllerContainer, match: imp.GetName()})
		}
		result.Notes = append(result.Notes, "the vm-import-controller log is shared by all imports; lines are filtered by the import name")
		return out, nil
	case componentImporter:
		var images []string
		for _, d := range nestedSlice(imp.Object, "status", "diskImportStatus") {
			if img := nestedString(d, "VirtualMachineImage"); img != "" {
				images = append(images, img)
			}
		}
		if len(images) == 0 {
			result.Notes = append(result.Notes, "the import has no disk images yet")
			return nil, nil
		}
		pods, err := listPods(ctx, cs, imp.GetNamespace(), labelCDIApp+"="+cdiAppValue)
		if err != nil {
			return nil, err
		}
		var matched []corev1.Pod
		for _, p := range pods {
			for _, img := range images {
				if strings.Contains(p.Name, img) {
					matched = append(matched, p)
					break
				}
			}
		}
		var out []podTarget
		for _, p := range newestFirst(matched, maxPodsPerKind) {
			out = append(out, podTarget{pod: p, component: componentImporter})
		}
		result.Notes = append(result.Notes, "images on the Longhorn V1 backing-image backend are downloaded by Longhorn, not CDI; use getVirtualMachineImportStatus to read the image conditions")
		return out, nil
	default:
		return nil, fmt.Errorf("component %q is not available for source=import (use controller or importer)", component)
	}
}

// podComponent classifies a pod created for a Forklift migration.
func podComponent(p corev1.Pod) string {
	switch {
	case p.Labels[labelForkliftApp] == "virt-v2v" || p.Labels[labelForkliftApp] == "virt-v2v-inspection":
		return componentConversion
	case strings.HasPrefix(p.Name, "populate-"):
		return componentPopulator
	case p.Labels[labelCDIApp] == cdiAppValue || strings.HasPrefix(p.Name, "importer-"):
		return componentImporter
	}
	return ""
}

func listPods(ctx context.Context, cs kubernetes.Interface, namespace, selector string) ([]corev1.Pod, error) {
	list, err := cs.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, fmt.Errorf("failed to list pods in %s with selector %q: %w", namespace, selector, err)
	}
	return list.Items, nil
}

// newestFirst sorts pods by creation time (newest first) and keeps at most limit pods.
func newestFirst(pods []corev1.Pod, limit int) []corev1.Pod {
	sort.SliceStable(pods, func(i, j int) bool {
		return pods[i].CreationTimestamp.After(pods[j].CreationTimestamp.Time)
	})
	if limit > 0 && len(pods) > limit {
		pods = pods[:limit]
	}
	return pods
}

// readPodLog reads and filters the log of one pod container and records its state.
func readPodLog(ctx context.Context, cs kubernetes.Interface, target podTarget, tail int64, errorsOnly bool) podLog {
	p := target.pod
	container := target.container
	if container == "" || !hasContainer(p, container) {
		if len(p.Spec.Containers) > 0 {
			container = p.Spec.Containers[0].Name
		}
	}
	out := podLog{
		Pod:        p.Name,
		Namespace:  p.Namespace,
		Component:  target.component,
		Container:  container,
		Phase:      string(p.Status.Phase),
		Node:       p.Spec.NodeName,
		FilteredBy: target.match,
	}
	if p.Status.StartTime != nil {
		out.Started = p.Status.StartTime.UTC().Format("2006-01-02T15:04:05Z")
	}
	for _, s := range p.Status.ContainerStatuses {
		if s.Name != container {
			continue
		}
		out.Restarts = s.RestartCount
		switch {
		case s.State.Waiting != nil:
			out.State = "Waiting: " + s.State.Waiting.Reason
			if s.State.Waiting.Message != "" {
				out.State += ": " + s.State.Waiting.Message
			}
		case s.State.Terminated != nil:
			out.State = fmt.Sprintf("Terminated: %s (exit code %d)", s.State.Terminated.Reason, s.State.Terminated.ExitCode)
			out.Message = strings.TrimSpace(s.State.Terminated.Message)
		case s.State.Running != nil:
			out.State = "Running"
		}
	}

	raw, err := cs.CoreV1().Pods(p.Namespace).GetLogs(p.Name, &corev1.PodLogOptions{
		Container: container,
		TailLines: &tail,
	}).DoRaw(ctx)
	if err != nil {
		out.LogError = err.Error()
		return out
	}
	out.Log = filterLogLines(string(raw), errorsOnly, target.match, maxReturnedLines)
	return out
}

func hasContainer(p corev1.Pod, name string) bool {
	for _, c := range p.Spec.Containers {
		if c.Name == name {
			return true
		}
	}
	return false
}
