package logpolicy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	ModeDaemonSet = "DaemonSet"
	ModeSidecar   = "Sidecar"

	PolicyLabelKey        = "logging.crolord.roliyal.com/policy"
	PolicyUIDAnnotation   = "logging.crolord.roliyal.com/policy-uid"
	SharedNodeAnnotation  = "logging.crolord.roliyal.com/shared-node"
	SharedNodesAnnotation = "logging.crolord.roliyal.com/shared-nodes"

	// These keys are shared with the existing, host-side ACK attestor.
	VerifiedNodeLabel     = "sls-logs.node-restriction.kubernetes.io/verified"
	SharedNodeLabel       = "sls-logs.node-restriction.kubernetes.io/shared-node"
	MemoryNodeTaint       = "memorylogs.example.com/ram-logs"
	VerifiedBootID        = "memorylogs.example.com/boot-id"
	VerifiedCachePath     = "memorylogs.example.com/cache-path"
	NodePoolLabel         = "memorylogs.example.com/pool"
	VerifiedDSFilesBootID = "logging.crolord.roliyal.com/ds-files-boot-id"
	sharedNodePool        = "shared"
)

var PolicyResource = schema.GroupVersionResource{
	Group: "logging.crolord.roliyal.com", Version: "v1alpha1", Resource: "logpolicies",
}

var PipelineResource = schema.GroupVersionResource{
	Group: "telemetry.alibabacloud.com", Version: "v1alpha1", Resource: "clusteraliyunpipelineconfigs",
}

type PolicySpec struct {
	TargetRef      TargetRef         `json:"targetRef"`
	Mode           string            `json:"mode"`
	NodeSelector   map[string]string `json:"nodeSelector,omitempty"`
	SLS            SLS               `json:"sls"`
	Files          []FileLog         `json:"files,omitempty"`
	SharedNodes    []string          `json:"sharedNodes,omitempty"`
	CollectorRef   CollectorRef      `json:"-"`
	ContainerNames []string          `json:"-"`
	SharedNode     string            `json:"-"`
}

type TargetRef struct {
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Namespace string `json:"-"`
}

type CollectorRef struct {
	Namespace string
	Name      string
	Container string
}

type SLS struct {
	Region   string `json:"region"`
	Project  string `json:"project"`
	Logstore string `json:"logstore"`
}

type FileLog struct {
	Container string `json:"container"`
	Directory string `json:"directory"`
	Pattern   string `json:"pattern"`
	SizeLimit string `json:"sizeLimit"`
}

type Options struct {
	CollectorRef CollectorRef
	MachineGroup string
	AccountID    string
	SidecarImage string
	DefaultSLS   SLS
}

var (
	slsProjectName  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`)
	slsLogstoreName = regexp.MustCompile(`^[a-z0-9][-a-z0-9_]{0,62}$`)
)

func (s SLS) valid() bool {
	return s.Region == "us-west-1" && slsProjectName.MatchString(s.Project) && slsLogstoreName.MatchString(s.Logstore)
}

func ValidateDefaultSLS(destination SLS) error {
	if (destination.Project == "" && destination.Logstore == "") || destination.valid() {
		return nil
	}
	return fmt.Errorf("configure a valid Silicon Valley default SLS project and logstore together")
}

func PolicyIdentity(uid types.UID) string {
	digest := sha256.Sum256([]byte(uid))
	return "crolord-lp-" + hex.EncodeToString(digest[:10])
}

func sharedNodeIdentity(name string) string {
	digest := sha256.Sum256([]byte(name))
	return "shared-" + hex.EncodeToString(digest[:10])
}

func canonicalSharedNodes(names []string) ([]string, error) {
	if len(names) < 2 || len(names) > 16 {
		return nil, fmt.Errorf("spec.sharedNodes must list between 2 and 16 Kubernetes node names")
	}
	names = slices.Clone(names)
	slices.Sort(names)
	for i, name := range names {
		if len(validation.IsDNS1123Subdomain(name)) != 0 {
			return nil, fmt.Errorf("spec.sharedNodes has invalid Kubernetes node name %q", name)
		}
		if i > 0 && names[i-1] == name {
			return nil, fmt.Errorf("spec.sharedNodes repeats Kubernetes node name %q", name)
		}
	}
	return names, nil
}

func FileVolumeName(index int) string { return fmt.Sprintf("crolord-log-file-%d", index) }

func decodeSpec(policy *unstructured.Unstructured, options Options) (PolicySpec, error) {
	var spec PolicySpec
	value, found, err := unstructured.NestedMap(policy.Object, "spec")
	if err != nil || !found {
		return spec, fmt.Errorf("LogPolicy spec is missing or invalid")
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return spec, err
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		return spec, err
	}
	if _, explicit := value["sls"]; !explicit {
		spec.SLS = options.DefaultSLS
		if pinned, found, err := unstructured.NestedMap(policy.Object, "status", "resolvedSLS"); err != nil {
			return spec, err
		} else if found {
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(pinned, &spec.SLS); err != nil {
				return spec, err
			}
		}
	}
	slices.SortFunc(spec.Files, func(a, b FileLog) int {
		if order := strings.Compare(a.Container, b.Container); order != 0 {
			return order
		}
		return strings.Compare(a.Directory, b.Directory)
	})
	spec.TargetRef.Namespace = policy.GetNamespace()
	spec.CollectorRef = options.CollectorRef
	node, singleShared := policy.GetAnnotations()[SharedNodeAnnotation]
	_, multipleShared := value["sharedNodes"]
	switch {
	case multipleShared:
		if singleShared {
			return spec, fmt.Errorf("spec.sharedNodes cannot be combined with %s", SharedNodeAnnotation)
		}
		spec.SharedNodes, err = canonicalSharedNodes(spec.SharedNodes)
		if err != nil {
			return spec, err
		}
		if pool, specified := spec.NodeSelector[NodePoolLabel]; specified && pool != sharedNodePool {
			return spec, fmt.Errorf("policy selector %q conflicts with spec.sharedNodes", NodePoolLabel)
		}
		if _, specified := spec.NodeSelector[SharedNodeLabel]; specified {
			return spec, fmt.Errorf("policy selector %q cannot be combined with spec.sharedNodes", SharedNodeLabel)
		}
		if spec.NodeSelector == nil {
			spec.NodeSelector = make(map[string]string)
		}
		spec.NodeSelector[NodePoolLabel] = sharedNodePool
	case singleShared:
		if len(validation.IsDNS1123Subdomain(node)) != 0 {
			return spec, fmt.Errorf("%s must name an existing Kubernetes node", SharedNodeAnnotation)
		}
		spec.SharedNode = node
		if spec.NodeSelector == nil {
			spec.NodeSelector = make(map[string]string)
		}
		for key, expected := range map[string]string{NodePoolLabel: sharedNodePool, SharedNodeLabel: sharedNodeIdentity(node)} {
			if value, specified := spec.NodeSelector[key]; specified && value != expected {
				return spec, fmt.Errorf("policy selector %q conflicts with shared-node placement", key)
			}
			spec.NodeSelector[key] = expected
		}
	default:
		if pool, specified := spec.NodeSelector[NodePoolLabel]; specified && pool != "dedicated" {
			return spec, fmt.Errorf("policy selector %q must select the dedicated node pool", NodePoolLabel)
		}
		if _, specified := spec.NodeSelector[SharedNodeLabel]; specified {
			return spec, fmt.Errorf("policy selector %q requires explicit shared-node placement", SharedNodeLabel)
		}
		if spec.NodeSelector == nil {
			spec.NodeSelector = make(map[string]string)
		}
		spec.NodeSelector[NodePoolLabel] = "dedicated"
	}
	if spec.TargetRef.Kind != "Deployment" || spec.TargetRef.Name == "" ||
		(spec.Mode != ModeDaemonSet && spec.Mode != ModeSidecar) {
		return spec, fmt.Errorf("targetRef must identify an existing Deployment and mode must be DaemonSet or Sidecar")
	}
	if spec.Mode == ModeSidecar && len(spec.Files) == 0 {
		return spec, fmt.Errorf("Sidecar mode requires at least one shared file input; standard streams use the existing DaemonSet")
	}
	if !spec.SLS.valid() {
		return spec, fmt.Errorf("a Silicon Valley SLS destination is required; configure platform defaults or provide spec.sls")
	}
	return spec, nil
}
