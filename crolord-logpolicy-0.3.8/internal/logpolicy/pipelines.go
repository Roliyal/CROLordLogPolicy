package logpolicy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	pipelineAPIVersion = "telemetry.alibabacloud.com/v1alpha1"
	pipelineKind       = "ClusterAliyunPipelineConfig"
)

var (
	collectorProject = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`)
	collectorStore   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,61}[a-z0-9]$`)
	collectorGroup   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,126}[a-z0-9]$`)
)

func ValidateMachineGroup(group string) error {
	if group != "" && !collectorGroup.MatchString(group) {
		return fmt.Errorf("invalid LoongCollector DaemonSet machine group")
	}
	return nil
}

func validPipelineRegion(region string) bool {
	return region == "us-west-1" || region == "us-east-1"
}

// BuildPipelines collects native CRI stdio through the platform DaemonSet in
// both modes. Each declared file is collected by exactly one of the two modes.
func BuildPipelines(namespace string, uid types.UID, spec PolicySpec, options Options) ([]*unstructured.Unstructured, error) {
	if uid == "" || len(validation.IsDNS1123Label(namespace)) != 0 {
		return nil, fmt.Errorf("valid policy namespace and UID are required")
	}
	if spec.Mode != "DaemonSet" && spec.Mode != "Sidecar" {
		return nil, fmt.Errorf("mode must be DaemonSet or Sidecar")
	}
	if spec.Mode == "Sidecar" && len(spec.Files) == 0 {
		return nil, fmt.Errorf("Sidecar mode requires file inputs")
	}
	if !validPipelineRegion(spec.SLS.Region) || !collectorProject.MatchString(spec.SLS.Project) ||
		!collectorStore.MatchString(spec.SLS.Logstore) {
		return nil, fmt.Errorf("a valid supported region, Project, and Logstore are required")
	}
	identity := PolicyIdentity(uid)
	if err := ValidateMachineGroup(options.MachineGroup); err != nil {
		return nil, err
	}
	if options.MachineGroup == identity {
		return nil, fmt.Errorf("DaemonSet and Sidecar machine groups must be distinct")
	}
	containers := slices.Clone(spec.ContainerNames)
	slices.Sort(containers)
	containers = slices.Compact(containers)
	for index, container := range containers {
		if len(validation.IsDNS1123Label(container)) != 0 {
			return nil, fmt.Errorf("invalid business container name in stdio scope")
		}
		containers[index] = regexp.QuoteMeta(container)
	}
	stdioFilters := pipelineFilters(namespace, identity, "")
	if len(containers) != 0 {
		stdioFilters["K8sContainerRegex"] = "^(" + strings.Join(containers, "|") + ")$"
	}
	rules := []*unstructured.Unstructured{
		buildAliyunPipeline(identity+"-stdio", identity, options.MachineGroup, uid, spec.SLS, map[string]any{
			"Type": "input_container_stdio", "IgnoringStdout": false, "IgnoringStderr": false,
			"AllowingIncludedByMultiConfigs": false, "ContainerFilters": stdioFilters,
		}),
	}

	seen := make(map[string]struct{}, len(spec.Files))
	for index, file := range spec.Files {
		if len(validation.IsDNS1123Label(file.Container)) != 0 {
			return nil, fmt.Errorf("file input %d must use a valid business container name", index)
		}
		originalPath, depth, err := pipelineFilePath(file.Directory, file.Pattern)
		if err != nil {
			return nil, fmt.Errorf("file input %d: %w", index, err)
		}
		key := file.Container + "\x00" + originalPath
		if _, exists := seen[key]; exists {
			return nil, fmt.Errorf("file input %d repeats a collection path", index)
		}
		seen[key] = struct{}{}
		group := options.MachineGroup
		input := map[string]any{
			"Type": "input_file", "FilePaths": []any{originalPath}, "FileEncoding": "utf8",
			"MaxDirSearchDepth": depth, "EnableContainerDiscovery": true,
			"AllowingIncludedByMultiConfigs": false,
			"ContainerFilters":               pipelineFilters(namespace, identity, file.Container),
		}
		if spec.Mode == "Sidecar" {
			group = identity
			input["FilePaths"] = []any{path.Join(sidecarInputDir(index, file), file.Pattern)}
			input["EnableContainerDiscovery"] = false
			input["TailSizeKB"] = int64(1048576)
			delete(input, "ContainerFilters")
		}
		rules = append(rules, buildAliyunPipeline(fmt.Sprintf("%s-file-%d", identity, index), identity, group, uid, spec.SLS, input))
	}
	return rules, nil
}

func buildAliyunPipeline(name, identity, group string, uid types.UID, destination SLS, input map[string]any) *unstructured.Unstructured {
	endpoint := destination.Region + "-intranet.log.aliyuncs.com"
	resource := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{
			// The ACK operator chooses its default account and regional credentials.
			"project": map[string]any{"name": destination.Project},
			"config": map[string]any{
				"inputs": []any{input},
				"flushers": []any{map[string]any{
					"Type": "flusher_sls", "Logstore": destination.Logstore, "Endpoint": endpoint,
					"Region": destination.Region, "TelemetryType": "logs",
				}},
			},
		},
	}}
	// An omitted machineGroups field delegates selection of the cluster's
	// default group to ACK. An explicit name asks ACK to create it if absent.
	setPipelineMachineGroup(resource, group)
	resource.SetAPIVersion(pipelineAPIVersion)
	resource.SetKind(pipelineKind)
	resource.SetName(name)
	resource.SetLabels(map[string]string{PolicyLabelKey: identity})
	resource.SetAnnotations(map[string]string{PolicyUIDAnnotation: string(uid)})
	return resource
}

func setPipelineMachineGroup(resource *unstructured.Unstructured, group string) {
	spec := resource.Object["spec"].(map[string]any)
	if group == "" {
		delete(spec, "machineGroups")
		return
	}
	spec["machineGroups"] = []any{map[string]any{"name": group}}
}

func pipelineFilters(namespace, label, container string) map[string]interface{} {
	filters := map[string]interface{}{
		"K8sNamespaceRegex": "^" + regexp.QuoteMeta(namespace) + "$",
		"IncludeK8sLabel":   map[string]interface{}{PolicyLabelKey: label},
	}
	if container != "" {
		filters["K8sContainerRegex"] = "^" + regexp.QuoteMeta(container) + "$"
	}
	return filters
}

// pipelineFilePath validates the collection glob before joining it to the mount.
// Native input_file supports fixed path components and one optional ** before the
// filename. Only the basename may contain the single-directory * wildcard.
func pipelineFilePath(directory, pattern string) (string, int64, error) {
	if !path.IsAbs(directory) || directory == "/" || path.Clean(directory) != directory ||
		strings.ContainsAny(directory, `:*?[]{}\`) || strings.ContainsFunc(directory, unicode.IsControl) {
		return "", 0, fmt.Errorf("directory must be a clean, non-root absolute path without glob characters")
	}
	if pattern == "" || path.IsAbs(pattern) || path.Clean(pattern) != pattern ||
		strings.ContainsAny(pattern, `:?[]{}\`) || strings.ContainsFunc(pattern, unicode.IsControl) {
		return "", 0, fmt.Errorf("pattern must be a clean relative file pattern")
	}

	parts := strings.Split(pattern, "/")
	var depth int64
	for index, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", 0, fmt.Errorf("pattern must remain inside the log directory")
		}
		if part == "**" && index == len(parts)-2 {
			// Use the documented maximum to avoid dropping deeply nested logs.
			depth = 1000
			continue
		}
		if strings.Contains(part, "**") || (index < len(parts)-1 && strings.Contains(part, "*")) {
			return "", 0, fmt.Errorf("use * in the filename or a single **/ before the filename")
		}
	}
	return path.Join(directory, pattern), depth, nil
}

// PipelineReady verifies the last effective cloud configuration. A positive
// operator response acknowledges configuration, not data-plane delivery or SLS ingestion.
func PipelineReady(object *unstructured.Unstructured, account string) (bool, string) {
	success, found, err := unstructured.NestedBool(object.Object, "status", "success")
	if !success {
		message, _, _ := unstructured.NestedString(object.Object, "status", "message")
		if strings.Contains(message, "GlobalAccountInfoMap") {
			return false, "SLS operator cannot resolve the Project account mapping for " + object.GetName() +
				"; verify the Project belongs to the ACK account and region."
		}
		if err == nil && !found && message == "" {
			return false, fmt.Sprintf("Waiting for SLS operator status for %s", object.GetName())
		}
		return false, fmt.Sprintf("SLS operator has not accepted %s; inspect status.message", object.GetName())
	}
	requested, _, _ := unstructured.NestedMap(object.Object, "spec")
	applied, appliedFound, err := unstructured.NestedMap(object.Object, "status", "lastAppliedConfig")
	if err != nil || !appliedFound || !sameAppliedCollectorRule(requested, applied, account) {
		return false, fmt.Sprintf("SLS operator acknowledgement does not match %s project, group, and pipeline", object.GetName())
	}
	return true, "SLS operator acknowledged current configuration"
}

func sameAppliedCollectorRule(requested, applied map[string]any, account string) bool {
	if !acknowledgedMachineGroup(requested, applied) {
		return false
	}
	wantProject, wantOK := requested["project"].(map[string]any)
	gotProject, gotOK := applied["project"].(map[string]any)
	if !wantOK || !gotOK || !equalCollectorJSON(wantProject["name"], gotProject["name"]) {
		return false
	}
	// The control-plane Project endpoint can be omitted or normalized to
	// the regional public name. The output endpoint still must be intranet.
	region := pipelineShippingRegion(requested)
	if region == "" {
		return false
	}
	if actual := gotProject["endpoint"]; actual != nil && actual != "" && !sameRegionProjectEndpoint(actual, region) {
		return false
	}
	if uid := gotProject["uid"]; account != "" && uid != nil && uid != "" && uid != account {
		return false
	}
	wantCfg, wantOK := requested["config"].(map[string]any)
	gotCfg, gotOK := applied["config"].(map[string]any)
	return wantOK && gotOK && equalCollectorJSON(
		normalizeCollectorRule(wantCfg, wantProject["name"]),
		normalizeCollectorRule(gotCfg, wantProject["name"]),
	)
}

// singleMachineGroup reads the supported absent-or-single group representation.
// Invalid specifications are distinct from omission.
func singleMachineGroup(value any) (string, bool) {
	if value == nil {
		return "", true
	}
	groups, ok := value.([]any)
	if !ok || len(groups) > 1 {
		return "", false
	}
	if len(groups) == 0 {
		return "", true
	}
	group, ok := groups[0].(map[string]any)
	name, named := group["name"].(string)
	return name, ok && named && len(group) == 1 && collectorGroup.MatchString(name)
}

func acknowledgedMachineGroup(requested, applied map[string]any) bool {
	want, validRequest := singleMachineGroup(requested["machineGroups"])
	got, validApplied := singleMachineGroup(applied["machineGroups"])
	if !validRequest || !validApplied {
		return false
	}
	if want != "" {
		return got == want
	}
	// The vendor's applied configuration includes filled defaults and stamps
	// the real cluster ID. Verify the derived default instead of accepting any group.
	cluster, _, _ := unstructured.NestedString(applied, "config", "configTags", "sls.crd.cluster")
	return cluster != "" && got == "k8s-group-"+cluster
}

func pipelineShippingRegion(spec map[string]any) string {
	config, _ := spec["config"].(map[string]any)
	flushers, _ := config["flushers"].([]any)
	if len(flushers) != 1 {
		return ""
	}
	flusher, _ := flushers[0].(map[string]any)
	region, _ := flusher["Region"].(string)
	if region == "" || flusher["Endpoint"] != region+"-intranet.log.aliyuncs.com" {
		return ""
	}
	return region
}

func sameRegionProjectEndpoint(endpoint any, region string) bool {
	return region != "" && (endpoint == region+"-intranet.log.aliyuncs.com" || endpoint == region+".log.aliyuncs.com")
}

func normalizeCollectorRule(config map[string]any, project any) map[string]any {
	clone := normalizeCollectorPluginFields(config, project)
	delete(clone, "name")
	delete(clone, "configTags")
	return clone
}

func normalizeCollectorPluginFields(config map[string]any, project any) map[string]any {
	clone := maps.Clone(config)
	removeEmptyPipelineFields(clone, "global", "processors", "sample", "aggregators")
	if inputs, ok := config["inputs"].([]any); ok && len(inputs) == 1 {
		if input, ok := inputs[0].(map[string]any); ok {
			clone["inputs"] = []any{normalizePipelineInput(input)}
		}
	}
	if flushers, ok := config["flushers"].([]any); ok && len(flushers) == 1 {
		if flusher, ok := flushers[0].(map[string]any); ok && equalCollectorJSON(flusher["Project"], project) {
			flusher = maps.Clone(flusher)
			delete(flusher, "Project")
			clone["flushers"] = []any{flusher}
		}
	}
	return clone
}

func normalizePipelineInput(input map[string]any) map[string]any {
	normalized := maps.Clone(input)
	for key, value := range map[string]any{
		"IgnoringStdout": false, "IgnoringStderr": false,
		"FileEncoding": "utf8", "MaxDirSearchDepth": int64(0), "EnableContainerDiscovery": false,
		"AllowingIncludedByMultiConfigs": false, "CollectingContainersMeta": false, "TailSizeKB": int64(1024),
	} {
		if equalCollectorJSON(input[key], value) {
			delete(normalized, key)
		}
	}
	if filters, ok := input["ContainerFilters"].(map[string]any); ok {
		filters = maps.Clone(filters)
		// Keep all populated filters because each affects collection scope.
		removeEmptyPipelineFields(filters, "K8sPodRegex", "K8sContainerRegex", "ExcludeK8sLabel",
			"IncludeEnv", "ExcludeEnv", "IncludeContainerLabel", "ExcludeContainerLabel")
		normalized["ContainerFilters"] = filters
	}
	return normalized
}

func equalCollectorJSON(a, b any) bool {
	want, wantErr := json.Marshal(a)
	got, gotErr := json.Marshal(b)
	return wantErr == nil && gotErr == nil && bytes.Equal(want, got)
}

// PipelineSpecDifference compares the complete admitted spec after removing
// only known, equivalent defaults and reports the first different field.
func PipelineSpecDifference(name, account string, desired, live any) string {
	requested, requestedOK := desired.(map[string]any)
	actual, actualOK := live.(map[string]any)
	if !requestedOK || !actualOK {
		return "spec"
	}
	region := pipelineShippingRegion(requested)
	return firstPipelineDifference("spec", normalizePipelineSpec(name, region, account, requested), normalizePipelineSpec(name, region, account, actual))
}

func normalizePipelineSpec(name, region, account string, spec map[string]any) map[string]any {
	result := maps.Clone(spec)
	if result["enableUpgradeOverride"] == nil || result["enableUpgradeOverride"] == false {
		delete(result, "enableUpgradeOverride")
	}
	removeEmptyPipelineFields(result, "logstores", "machineGroups")

	var projectName any
	if project, ok := spec["project"].(map[string]any); ok {
		normalized := maps.Clone(project)
		removeEmptyPipelineFields(normalized, "description", "endpoint", "uid")
		// The operator can report its resolved control-plane defaults. Legacy
		// objects are also readable if they select exactly this region/account;
		// they still require an independent, successful vendor acknowledgement.
		if sameRegionProjectEndpoint(normalized["endpoint"], region) {
			delete(normalized, "endpoint")
		}
		if account != "" && normalized["uid"] == account {
			delete(normalized, "uid")
		}
		result["project"] = normalized
		projectName = project["name"]
	}
	if config, ok := spec["config"].(map[string]any); ok {
		normalized := normalizeCollectorPluginFields(config, projectName)
		removeEmptyPipelineFields(normalized, "name", "configTags")
		if name != "" && normalized["name"] == name {
			delete(normalized, "name")
		}
		result["config"] = normalized
	}
	return result
}

func removeEmptyPipelineFields(object map[string]any, keys ...string) {
	for _, key := range keys {
		switch value := object[key].(type) {
		case nil:
			delete(object, key)
		case string:
			if value == "" {
				delete(object, key)
			}
		case []any:
			if len(value) == 0 {
				delete(object, key)
			}
		case map[string]any:
			if len(value) == 0 {
				delete(object, key)
			}
		}
	}
}

func firstPipelineDifference(path string, want, got any) string {
	if equalCollectorJSON(want, got) {
		return ""
	}
	switch expected := want.(type) {
	case map[string]any:
		actual, ok := got.(map[string]any)
		if ok {
			keys := make(map[string]struct{}, len(expected)+len(actual))
			for key := range expected {
				keys[key] = struct{}{}
			}
			for key := range actual {
				keys[key] = struct{}{}
			}
			for _, key := range slices.Sorted(maps.Keys(keys)) {
				left, haveLeft := expected[key]
				right, haveRight := actual[key]
				fieldPath := path + "." + key
				if haveLeft != haveRight {
					return fieldPath
				}
				if diff := firstPipelineDifference(fieldPath, left, right); diff != "" {
					return diff
				}
			}
		}
	case []any:
		actual, ok := got.([]any)
		if ok && len(expected) == len(actual) {
			for i, value := range expected {
				if diff := firstPipelineDifference(fmt.Sprintf("%s[%d]", path, i), value, actual[i]); diff != "" {
					return diff
				}
			}
		}
	}
	return path
}
