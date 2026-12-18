package virtualization

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/harvester/harvester-mcp-server/pkg/client"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	k8sfake "k8s.io/client-go/kubernetes/fake"
)

// fakeToolsClient is an in-memory toolsClient keyed by lower-case kind.
type fakeToolsClient struct {
	objects   map[string][]*unstructured.Unstructured
	clientset kubernetes.Interface
}

func (f *fakeToolsClient) GetResource(_ context.Context, params client.GetParams) (*unstructured.Unstructured, error) {
	for _, o := range f.objects[strings.ToLower(params.Kind)] {
		if o.GetName() == params.Name && (params.Namespace == "" || o.GetNamespace() == params.Namespace) {
			return o.DeepCopy(), nil
		}
	}
	return nil, apierrors.NewNotFound(schema.GroupResource{Resource: params.Kind}, params.Name)
}

func (f *fakeToolsClient) GetResources(_ context.Context, params client.ListParams) ([]*unstructured.Unstructured, error) {
	var out []*unstructured.Unstructured
	for _, o := range f.objects[strings.ToLower(params.Kind)] {
		if params.Namespace == "" || o.GetNamespace() == params.Namespace {
			out = append(out, o.DeepCopy())
		}
	}
	return out, nil
}

func (f *fakeToolsClient) GetResourceInterface(context.Context, string, string, string, schema.GroupVersionResource) (dynamic.ResourceInterface, error) {
	return nil, nil
}

func (f *fakeToolsClient) CreateClientSet(context.Context, string, string) (kubernetes.Interface, error) {
	return f.clientset, nil
}

func (f *fakeToolsClient) GetClusterID(_ context.Context, _ string, cluster string) (string, error) {
	return cluster, nil
}

func obj(t *testing.T, raw string) *unstructured.Unstructured {
	t.Helper()
	u := &unstructured.Unstructured{}
	require.NoError(t, json.Unmarshal([]byte(raw), &u.Object))
	return u
}

// llmPart unmarshals the "llm" field of an MCP response into out.
func llmPart(t *testing.T, res *mcp.CallToolResult, out any) {
	t.Helper()
	require.Len(t, res.Content, 1)
	text := res.Content[0].(*mcp.TextContent).Text
	var envelope struct {
		LLM json.RawMessage `json:"llm"`
	}
	require.NoError(t, json.Unmarshal([]byte(text), &envelope))
	require.NoError(t, json.Unmarshal(envelope.LLM, out))
}

func fixNow(t *testing.T, ts string) {
	t.Helper()
	orig := nowFunc
	now, err := time.Parse(time.RFC3339, ts)
	require.NoError(t, err)
	nowFunc = func() time.Time { return now }
	t.Cleanup(func() { nowFunc = orig })
}

const failedPlan = `{
  "apiVersion": "forklift.konveyor.io/v1beta1", "kind": "Plan",
  "metadata": {"name": "migrate-win", "namespace": "forklift", "uid": "plan-uid-1", "creationTimestamp": "2026-12-01T10:00:00Z"},
  "spec": {
    "targetNamespace": "default",
    "provider": {"source": {"name": "vsphere"}, "destination": {"name": "host"}},
    "map": {"network": {"name": "net"}, "storage": {"name": "sto"}},
    "vms": [{"id": "vm-1", "name": "win2022"}, {"id": "vm-2", "name": "sles15"}]
  },
  "status": {
    "conditions": [
      {"type": "Ready", "status": "True", "category": "Required", "lastTransitionTime": "2026-12-01T10:00:05Z"},
      {"type": "Failed", "status": "True", "category": "Advisory", "lastTransitionTime": "2026-12-01T10:20:00Z"}
    ],
    "migration": {
      "started": "2026-12-01T10:01:00Z", "completed": "2026-12-01T10:20:00Z",
      "vms": [
        {"id": "vm-1", "name": "win2022", "phase": "Completed",
         "started": "2026-12-01T10:01:00Z", "completed": "2026-12-01T10:20:00Z",
         "error": {"phase": "ConvertGuest", "reasons": ["virt-v2v: error: inspection could not detect the source guest"]},
         "conditions": [{"type": "Failed", "status": "True", "category": "Advisory", "message": "The VM migration has FAILED."}],
         "pipeline": [
           {"name": "Initialize", "description": "Initialize migration.", "phase": "Completed",
            "started": "2026-12-01T10:01:00Z", "completed": "2026-12-01T10:01:10Z", "progress": {"total": 1, "completed": 1}},
           {"name": "DiskAllocation", "phase": "Completed", "annotations": {"unit": "MB"},
            "started": "2026-12-01T10:01:10Z", "completed": "2026-12-01T10:02:10Z", "progress": {"total": 40960, "completed": 40960}},
           {"name": "ImageConversion", "phase": "Running", "started": "2026-12-01T10:02:10Z", "completed": "2026-12-01T10:20:00Z",
            "progress": {"total": 1, "completed": 0},
            "error": {"phase": "Running", "reasons": ["Guest conversion failed. See pod logs for details."]}},
           {"name": "VirtualMachineCreation", "phase": "Pending", "progress": {"total": 1, "completed": 0}}
         ]},
        {"id": "vm-2", "name": "sles15", "phase": "CopyDisks", "started": "2026-12-01T10:01:00Z",
         "pipeline": [
           {"name": "Initialize", "phase": "Completed", "started": "2026-12-01T10:01:00Z", "completed": "2026-12-01T10:01:05Z"},
           {"name": "DiskTransfer", "phase": "Running", "annotations": {"unit": "MB"}, "started": "2026-12-01T10:01:05Z",
            "progress": {"total": 20480, "completed": 5120}}
         ],
         "warm": {"successes": 2, "failures": 0, "nextPrecopyAt": "2026-12-01T11:00:00Z",
                  "precopies": [{"start": "2026-12-01T10:05:00Z", "end": "2026-12-01T10:06:00Z"}]}}
      ]
    }
  }
}`

const migrationForPlan = `{
  "apiVersion": "forklift.konveyor.io/v1beta1", "kind": "Migration",
  "metadata": {"name": "migrate-win-abc", "namespace": "forklift", "creationTimestamp": "2026-12-01T10:00:30Z"},
  "spec": {"plan": {"name": "migrate-win", "namespace": "forklift"}},
  "status": {"conditions": [{"type": "Failed", "status": "True"}]}
}`

func TestFilterLogLines(t *testing.T) {
	// Lines taken from a successful Windows conversion in a lab cluster plus a synthetic fatal error.
	raw := strings.Join([]string{
		"[  11.1] Setting a random seed",
		"guestfsd: error: /etc/machine-id: No such file or directory",
		"libguestfs: trace: lstatns = NULL (error)",
		`\x1b[0;1;31m/usr/lib/tmpfiles.d/systemd.conf:22: Failed to resolve group 'systemd-journal': Unknown group\x1b[0m`,
		"Failed to determine unit we run in, ignoring: No data available",
		"net_failover           24576  1 virtio_net",
		"[    2.366319][   T10] cfg80211: failed to load regulatory.db",
		"[  11.2] SELinux relabelling",
		"Copying disk 1/1",
		"virt-v2v: error: inspection could not detect the source guest (or physical machine).",
		"some normal line",
		"[  11.3] Finishing off",
	}, "\n")

	tests := map[string]struct {
		errorsOnly bool
		match      string
		max        int
		wantLines  []string
		truncated  bool
	}{
		"errors only drops libguestfs noise and keeps virt-v2v errors": {
			errorsOnly: true,
			wantLines:  []string{"virt-v2v: error: inspection could not detect the source guest (or physical machine)."},
		},
		"all lines capped keeps newest": {
			max:       2,
			wantLines: []string{"some normal line", "[  11.3] Finishing off"},
			truncated: true,
		},
		"match filters a shared controller log": {
			match:     "copying",
			wantLines: []string{"Copying disk 1/1"},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got := filterLogLines(raw, tc.errorsOnly, tc.match, tc.max)
			assert.Equal(t, tc.wantLines, got.Lines)
			assert.Equal(t, tc.truncated, got.Truncated)
			assert.Equal(t, 12, got.LinesRead)
			assert.Equal(t, "[  11.3] Finishing off", got.LastProgress)
			assert.Len(t, got.ProgressMarker, 3)
		})
	}
}

func TestPlanState(t *testing.T) {
	tests := map[string]struct {
		conds    []condition
		archived bool
		want     string
	}{
		"running":   {conds: []condition{{Type: "Ready", Status: "True"}, {Type: "Executing", Status: "True"}}, want: "Running"},
		"succeeded": {conds: []condition{{Type: "Succeeded", Status: "True"}}, want: "Succeeded"},
		"blocked":   {conds: []condition{{Type: "VMNotFound", Status: "True", Category: "Critical"}}, want: "Blocked"},
		"ready":     {conds: []condition{{Type: "Ready", Status: "True"}}, want: "Ready"},
		"not ready": {conds: []condition{{Type: "Ready", Status: "False"}}, want: "NotReady"},
		"archived":  {conds: []condition{{Type: "Succeeded", Status: "True"}}, archived: true, want: "Archived"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, planState(tc.conds, tc.archived))
		})
	}
}

func TestListMigrationPlans(t *testing.T) {
	fixNow(t, "2026-12-01T10:30:00Z")
	tools := NewTools(&fakeToolsClient{objects: map[string][]*unstructured.Unstructured{
		"forkliftplan": {obj(t, failedPlan)},
	}}, true)

	res, _, err := tools.listMigrationPlans(context.Background(), nil, listMigrationPlansParams{Cluster: "c-1", Namespace: "forklift"})
	require.NoError(t, err)

	var plans []planSummary
	llmPart(t, res, &plans)
	require.Len(t, plans, 1)
	p := plans[0]
	assert.Equal(t, "Failed", p.State)
	assert.Equal(t, "cold", p.Type)
	assert.Equal(t, "vsphere", p.SourceProvider)
	assert.Equal(t, "default", p.TargetNamespace)
	assert.Equal(t, 2, p.VMCount)
	assert.Equal(t, "19m0s", p.Duration)
	require.Len(t, p.VMs, 2)
	assert.Equal(t, "Failed", p.VMs[0].State)
	assert.Equal(t, "ImageConversion", p.VMs[0].FailedStep)
	assert.Equal(t, "Running", p.VMs[1].State)
	assert.Equal(t, "DiskTransfer", p.VMs[1].CurrentStep)
}

func TestGetMigrationPlanStatus(t *testing.T) {
	fixNow(t, "2026-12-01T10:30:00Z")
	fc := &fakeToolsClient{objects: map[string][]*unstructured.Unstructured{
		"forkliftplan":      {obj(t, failedPlan)},
		"forkliftmigration": {obj(t, migrationForPlan)},
	}}
	tools := NewTools(fc, true)

	t.Run("all VMs", func(t *testing.T) {
		res, _, err := tools.getMigrationPlanStatus(context.Background(), nil, getMigrationPlanStatusParams{Cluster: "c-1", Namespace: "forklift", Name: "migrate-win"})
		require.NoError(t, err)
		var got planStatusResult
		llmPart(t, res, &got)

		require.Len(t, got.VMs, 2)
		assert.Equal(t, []string{"migrate-win-abc (Failed, created 2026-12-01T10:00:30Z)"}, got.Migrations)

		win := got.VMs[0]
		require.Len(t, win.Pipeline, 4)
		assert.Equal(t, "Completed", win.Pipeline[0].Phase)
		assert.Equal(t, "10s", win.Pipeline[0].Duration)
		assert.Equal(t, "40.0 / 40.0 GB", win.Pipeline[1].Progress)
		assert.Equal(t, "Failed", win.Pipeline[2].Phase)
		assert.Equal(t, "conversion", win.Pipeline[2].Logs)
		assert.Equal(t, "Pending", win.Pipeline[3].Phase)
		assert.Contains(t, win.Error, "inspection could not detect")

		sles := got.VMs[1]
		assert.Equal(t, "Running", sles.Pipeline[1].Phase)
		assert.Equal(t, "5.0 / 20.0 GB", sles.Pipeline[1].Progress)
		assert.Equal(t, int64(25), *sles.Pipeline[1].Percent)
		assert.Equal(t, "28m55s", sles.Pipeline[1].Duration)
		require.NotNil(t, sles.Warm)
		assert.Equal(t, int64(2), sles.Warm.Successes)
		assert.Equal(t, 1, sles.Warm.Precopies)
		assert.NotEmpty(t, got.Hints)
	})

	t.Run("filter by VM name", func(t *testing.T) {
		res, _, err := tools.getMigrationPlanStatus(context.Background(), nil, getMigrationPlanStatusParams{Cluster: "c-1", Namespace: "forklift", Name: "migrate-win", VM: "SLES15"})
		require.NoError(t, err)
		var got planStatusResult
		llmPart(t, res, &got)
		require.Len(t, got.VMs, 1)
		assert.Equal(t, "vm-2", got.VMs[0].ID)
	})

	t.Run("unknown VM", func(t *testing.T) {
		_, _, err := tools.getMigrationPlanStatus(context.Background(), nil, getMigrationPlanStatusParams{Cluster: "c-1", Namespace: "forklift", Name: "migrate-win", VM: "nope"})
		assert.ErrorContains(t, err, `VM "nope" not found`)
	})

	t.Run("missing name", func(t *testing.T) {
		_, _, err := tools.getMigrationPlanStatus(context.Background(), nil, getMigrationPlanStatusParams{Cluster: "c-1", Namespace: "forklift"})
		assert.ErrorContains(t, err, `parameter "name" is required`)
	})

	t.Run("plan not found", func(t *testing.T) {
		_, _, err := tools.getMigrationPlanStatus(context.Background(), nil, getMigrationPlanStatusParams{Cluster: "c-1", Namespace: "forklift", Name: "other"})
		assert.ErrorContains(t, err, "failed to get migration plan forklift/other")
	})
}

const vmwareSource = `{
  "apiVersion": "migration.harvesterhci.io/v1beta1", "kind": "VmwareSource",
  "metadata": {"name": "vcenter", "namespace": "default"},
  "status": {"status": "clusterReady", "conditions": [{"type": "ClusterReady", "status": "True"}]}
}`

func importObj(status, extraStatus string) string {
	return `{
  "apiVersion": "migration.harvesterhci.io/v1beta1", "kind": "VirtualMachineImport",
  "metadata": {"name": "web-01", "namespace": "default", "creationTimestamp": "2026-12-01T09:00:00Z"},
  "spec": {"virtualMachineName": "Web-01", "sourceCluster": {"kind": "VmwareSource", "name": "vcenter", "namespace": "default"},
           "networkMapping": [{"sourceNetwork": "VM Network", "destinationNetwork": "default/vlan1"}]},
  "status": {"importStatus": "` + status + `", "importedVirtualMachineName": "web-01"` + extraStatus + `}
}`
}

func TestGetVirtualMachineImportStatus(t *testing.T) {
	fixNow(t, "2026-12-01T09:30:00Z")

	exporting := `, "importConditions": [
      {"type": "VMShutdownGuest", "status": "True", "lastUpdateTime": "2026-12-01T09:01:00Z"},
      {"type": "VMPoweredOff", "status": "True", "lastUpdateTime": "2026-12-01T09:02:00Z"}]`
	exportFailed := exporting[:len(exporting)-1] + `,
      {"type": "VMExportFailed", "status": "True", "lastUpdateTime": "2026-12-01T09:10:00Z", "message": "error exporting VM: lease timeout"}]`
	importing := `, "importConditions": [
      {"type": "VMShutdownGuest", "status": "True", "lastUpdateTime": "2026-12-01T09:01:00Z"},
      {"type": "VMPoweredOff", "status": "True", "lastUpdateTime": "2026-12-01T09:02:00Z"},
      {"type": "VMExported", "status": "True", "lastUpdateTime": "2026-12-01T09:12:00Z"}],
    "diskImportStatus": [{"diskName": "disk-0.img", "diskSize": 10737418240, "VirtualMachineImage": "image-abcde", "busType": "scsi",
      "diskConditions": [{"type": "VirtualMachineImageSubmitted", "status": "True", "lastUpdateTime": "2026-12-01T09:13:00Z"}]}]`
	image := `{"apiVersion": "harvesterhci.io/v1beta1", "kind": "VirtualMachineImage",
	  "metadata": {"name": "image-abcde", "namespace": "default"},
	  "spec": {"backend": "cdi"}, "status": {"progress": 42, "storageClassName": "lvm-thin"}}`

	tests := map[string]struct {
		status      string
		extra       string
		wantState   string
		wantStage   string
		wantPhases  []string
		wantHint    string
		wantStage3  string
		wantProgres string
	}{
		"exporting disks": {
			status: "sourceReady", extra: exporting,
			wantState: "Running", wantStage: "Export disks",
			wantPhases: []string{"Completed", "Completed", "Completed", "Running", "Pending", "Pending", "Pending"},
			wantHint:   "scratch space",
		},
		"export failed": {
			status: "VMMigrationFailed", extra: exportFailed,
			wantState: "Failed", wantStage: "Export disks",
			wantPhases: []string{"Completed", "Completed", "Completed", "Failed", "Pending", "Pending", "Pending"},
			wantStage3: "error exporting VM: lease timeout",
		},
		"invalid spec": {
			status: "virtualMachineImportInvalid", extra: "",
			wantState: "Failed", wantStage: "Preflight checks",
			wantPhases: []string{"Failed", "Pending", "Pending", "Pending", "Pending", "Pending", "Pending"},
			wantHint:   "getMigrationLogs",
		},
		"importing images": {
			status: "diskImageSubmitted", extra: importing,
			wantState: "Running", wantStage: "Import disk images",
			wantPhases:  []string{"Completed", "Completed", "Completed", "Completed", "Running", "Pending", "Pending"},
			wantProgres: "disk-0.img 42%",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			tools := NewTools(&fakeToolsClient{objects: map[string][]*unstructured.Unstructured{
				"virtualmachineimport": {obj(t, importObj(tc.status, tc.extra))},
				"vmwaresource":         {obj(t, vmwareSource)},
				"virtualmachineimage":  {obj(t, image)},
			}}, true)
			res, _, err := tools.getVirtualMachineImportStatus(context.Background(), nil, getVirtualMachineImportStatusParams{Cluster: "c-1", Namespace: "default", Name: "web-01"})
			require.NoError(t, err)

			var got importStatusResult
			llmPart(t, res, &got)
			assert.Equal(t, tc.wantState, got.Summary.State)
			assert.Equal(t, tc.wantStage, got.Summary.CurrentStage)
			var phases []string
			for _, s := range got.Stages {
				phases = append(phases, s.Phase)
			}
			assert.Equal(t, tc.wantPhases, phases)
			if tc.wantHint != "" {
				assert.Contains(t, strings.Join(got.Hints, " "), tc.wantHint)
			}
			if tc.wantStage3 != "" {
				assert.Equal(t, tc.wantStage3, got.Stages[3].Detail)
				assert.Equal(t, "8m0s", got.Stages[3].Duration)
			}
			if tc.wantProgres != "" {
				assert.Equal(t, tc.wantProgres, got.Stages[4].Progress)
				require.Len(t, got.Disks, 1)
				assert.Equal(t, "cdi", got.Disks[0].ImageBackend)
			}
			assert.Equal(t, "clusterReady", got.Source["status"])
		})
	}
}

func TestListVirtualMachineImports(t *testing.T) {
	tools := NewTools(&fakeToolsClient{objects: map[string][]*unstructured.Unstructured{
		"virtualmachineimport": {obj(t, importObj("virtualMachineRunning", ""))},
	}}, true)
	res, _, err := tools.listVirtualMachineImports(context.Background(), nil, listVirtualMachineImportsParams{Cluster: "c-1"})
	require.NoError(t, err)
	var got []importSummary
	llmPart(t, res, &got)
	require.Len(t, got, 1)
	assert.Equal(t, "Completed", got[0].State)
	assert.Equal(t, "Web-01", got[0].SourceVM)
	assert.Equal(t, 1, got[0].NetworkMappings)
	assert.Contains(t, res.Content[0].(*mcp.TextContent).Text, steveTypeVirtualMachineImport)
}

func pod(name, ns string, labels map[string]string, container string, created time.Time) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: labels, CreationTimestamp: metav1.NewTime(created)},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: container}}},
		Status: corev1.PodStatus{
			Phase: corev1.PodFailed,
			ContainerStatuses: []corev1.ContainerStatus{{Name: container, State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{Reason: "Error", ExitCode: 1, Message: "virt-v2v: error: boom"},
			}}},
		},
	}
}

func TestGetMigrationLogs(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	objects := []runtime.Object{
		pod("migrate-win-vm-1-old", "default", map[string]string{"forklift.app": "virt-v2v", "plan": "plan-uid-1", "vmID": "vm-1"}, "virt-v2v", base),
		pod("migrate-win-vm-1-new", "default", map[string]string{"forklift.app": "virt-v2v", "plan": "plan-uid-1", "vmID": "vm-1"}, "virt-v2v", base.Add(time.Minute)),
		pod("importer-prime-xyz", "default", map[string]string{"app": "containerized-data-importer", "plan": "plan-uid-1", "vmID": "vm-2"}, "importer", base),
		pod("forklift-controller-abc", "forklift", map[string]string{"app": "forklift", "control-plane": "controller-manager"}, "main", base),
		pod("harvester-vm-import-controller-abc", "harvester-system", map[string]string{"app.kubernetes.io/name": "harvester-vm-import-controller"}, "harvester-vm-import-controller", base),
	}
	fc := &fakeToolsClient{
		objects: map[string][]*unstructured.Unstructured{
			"forkliftplan":         {obj(t, failedPlan)},
			"virtualmachineimport": {obj(t, importObj("virtualMachineImportInvalid", ""))},
		},
		clientset: k8sfake.NewSimpleClientset(objects...),
	}
	tools := NewTools(fc, true)

	tests := map[string]struct {
		params        getMigrationLogsParams
		wantComponent string
		wantPods      []string
		wantErr       string
	}{
		"forklift auto picks the conversion pod of the failed VM": {
			params:        getMigrationLogsParams{Cluster: "c-1", Source: "forklift", Namespace: "forklift", Name: "migrate-win", VM: "win2022"},
			wantComponent: "conversion",
			wantPods:      []string{"migrate-win-vm-1-new", "migrate-win-vm-1-old"},
		},
		"forklift auto without VM uses the failed step": {
			params:        getMigrationLogsParams{Cluster: "c-1", Source: "forklift", Namespace: "forklift", Name: "migrate-win"},
			wantComponent: "conversion",
			wantPods:      []string{"migrate-win-vm-1-new", "migrate-win-vm-1-old"},
		},
		"forklift importer for running disk transfer": {
			params:        getMigrationLogsParams{Cluster: "c-1", Source: "forklift", Namespace: "forklift", Name: "migrate-win", VM: "vm-2"},
			wantComponent: "importer",
			wantPods:      []string{"importer-prime-xyz"},
		},
		"forklift controller": {
			params:        getMigrationLogsParams{Cluster: "c-1", Source: "forklift", Namespace: "forklift", Name: "migrate-win", Component: "controller"},
			wantComponent: "controller",
			wantPods:      []string{"forklift-controller-abc"},
		},
		"import auto uses the controller": {
			params:        getMigrationLogsParams{Cluster: "c-1", Source: "import", Namespace: "default", Name: "web-01"},
			wantComponent: "controller",
			wantPods:      []string{"harvester-vm-import-controller-abc"},
		},
		"bad source": {
			params:  getMigrationLogsParams{Cluster: "c-1", Source: "coriolis", Namespace: "x", Name: "y"},
			wantErr: `parameter "source" must be`,
		},
		"bad component": {
			params:  getMigrationLogsParams{Cluster: "c-1", Source: "forklift", Namespace: "forklift", Name: "migrate-win", Component: "kernel"},
			wantErr: `unknown component "kernel"`,
		},
		"unknown VM": {
			params:  getMigrationLogsParams{Cluster: "c-1", Source: "forklift", Namespace: "forklift", Name: "migrate-win", VM: "nope"},
			wantErr: `VM "nope" not found`,
		},
		"populator not valid for import": {
			params:  getMigrationLogsParams{Cluster: "c-1", Source: "import", Namespace: "default", Name: "web-01", Component: "populator"},
			wantErr: "not available for source=import",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			res, _, err := tools.getMigrationLogs(context.Background(), nil, tc.params)
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			var got migrationLogsResult
			llmPart(t, res, &got)
			assert.Equal(t, tc.wantComponent, got.Component)
			var names []string
			for _, p := range got.Pods {
				names = append(names, p.Pod)
				assert.Equal(t, 1, p.Log.LinesRead, "fake clientset returns one log line")
				assert.Contains(t, p.State, "Terminated: Error (exit code 1)")
			}
			assert.Equal(t, tc.wantPods, names)
			if tc.wantComponent == "conversion" {
				assert.Equal(t, "virt-v2v: error: boom", got.Pods[0].Message)
			}
		})
	}
}

func TestMigrationToolsRegistration(t *testing.T) {
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
	NewTools(&fakeToolsClient{}, true).AddTools(server)

	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	_, err := server.Connect(ctx, serverTransport, nil)
	require.NoError(t, err)
	session, err := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "v0"}, nil).Connect(ctx, clientTransport, nil)
	require.NoError(t, err)
	defer session.Close()

	res, err := session.ListTools(ctx, nil)
	require.NoError(t, err)
	toolsets := map[string]string{}
	for _, tool := range res.Tools {
		toolsets[tool.Name], _ = tool.Meta[toolsSetAnn].(string)
	}

	// rancher-ai-agent compares toolsets as exact strings: each tool has exactly one
	for _, name := range []string{"listVirtualMachineImports", "getVirtualMachineImportStatus", "listMigrationPlans", "getMigrationPlanStatus", "getMigrationLogs"} {
		assert.Equal(t, "vm-migration", toolsets[name], name)
	}
	for _, name := range []string{"listVirtualMachines", "listVolumes", "listVirtualMachineNetworks", "listNodes", "inspectVolume", "listClusterNetworks"} {
		assert.Equal(t, "virtualization", toolsets[name], name)
	}
	_, hasCreate := toolsets["createVirtualMachine"]
	assert.False(t, hasCreate, "read-only mode must not register write tools")
}
