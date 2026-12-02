package logpolicy

import (
	"fmt"
	"path"
	"regexp"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	SidecarContainerName = "crolord-loongcollector"
	SidecarSeedName      = "crolord-collector-seed"

	collectorInputDir = "/ack-memory-logs/input"
	collectorInit     = "/etc/init.d/loongcollectord"
	collectorCache    = "/ack-memory-logs/cache"
	// The Pod shares this budget among the application, other Sidecars, and
	// LoongCollector. Give the collector's full drain a chance on planned stops.
	collectorTerminationGrace = int64(120)
	collectorCheckpointEnv    = "LOONG_CHECK_POINT_DUMP_INTERVAL"
)

var collectorAccount = regexp.MustCompile(`^[1-9][0-9]{5,19}$`)
var collectorImage = regexp.MustCompile(`^[a-z0-9][a-z0-9:.\-]*(/[a-z0-9][a-z0-9._-]*)+(:[A-Za-z0-9_][A-Za-z0-9_.-]*)?@sha256:[0-9a-f]{64}$`)

func sidecarInputDir(index int, file FileLog) string {
	return path.Join(collectorInputDir, file.Container, fmt.Sprintf("files-%d", index))
}

// collectorRuntimeVolumes retain the commercial image's legacy installation
// layout without mounting the immutable image root writable.
var collectorRuntimeVolumes = []struct {
	name, mount, size string
}{
	{"crolord-collector-install", "/usr/local/ilogtail", "384Mi"},
	{"crolord-collector-config", "/etc/ilogtail", "32Mi"},
	{"crolord-collector-cache", collectorCache, "64Mi"},
	{"crolord-collector-tmp", "/tmp", "32Mi"},
	{"crolord-collector-run", "/run", "8Mi"},
	{"crolord-collector-lock", "/var/lock", "8Mi"},
}

// Keep the image's startup assets, including region config and linked plugins.
// The mounts here have different names from the paths copied out of the image.
const collectorSeedScript = `set -eu
umask 022
test -x /etc/init.d/loongcollectord || {
  echo "Official LoongCollector service script missing from image" >&2
  exit 1
}
test -s "$ALIYUN_LOGTAIL_CONFIG" || {
  echo "Official regional LoongCollector config missing from image" >&2
  exit 1
}
for dir in /usr/local/ilogtail /etc/ilogtail /ack-memory-logs/seed-install /ack-memory-logs/seed-config; do
  test -d "$dir"
done
for dir in /ack-memory-logs/seed-install /ack-memory-logs/seed-config /tmp; do
  test "$(stat -f -c %T "$dir")" = tmpfs
done
cp -R -p --no-preserve=ownership /usr/local/ilogtail/. /ack-memory-logs/seed-install/
cp -R -p --no-preserve=ownership /etc/ilogtail/. /ack-memory-logs/seed-config/
`

const collectorRunPrefix = `set -eu
umask 022
ulimit -c 0
for dir in /usr/local/ilogtail /etc/ilogtail /ack-memory-logs/cache /tmp /run /var/lock; do
  test "$(stat -f -c %T "$dir")" = tmpfs
done
test -s "$ALIYUN_LOGTAIL_CONFIG"
mkdir -p /run/lock /var/lock/subsys
stop() {
`

const previousCollectorStop = `  trap - TERM INT
  /etc/init.d/loongcollectord stop >>/tmp/loongcollector-service.log 2>&1 || true
  exit 0
`

const collectorStop = `  trap '' TERM INT
  # A native Sidecar receives TERM after the application stops. Start
  # draining immediately because the workload shares the grace budget.
  if ! /etc/init.d/loongcollectord stop >>/tmp/loongcollector-service.log 2>&1; then
    echo "LoongCollector could not complete its stop; inspect the Sidecar service log" >&2
    exit 1
  fi
  exit 0
`

const collectorRunSuffix = `}
trap stop TERM INT
if ! /etc/init.d/loongcollectord start >>/tmp/loongcollector-service.log 2>&1; then
  echo "LoongCollector startup failed; inspect /tmp/loongcollector-service.log in the Sidecar" >&2
  exit 1
fi
pause() {
  sleep "$1" &
  wait "$!" || true
}
for (( attempt=0; attempt<15; attempt++ )); do
  if /etc/init.d/loongcollectord status >/dev/null 2>&1; then
    break
  fi
  pause 2
done
while /etc/init.d/loongcollectord status >/dev/null 2>&1; do
  pause 5
done
echo "LoongCollector service stopped" >&2
exit 1
`

const collectorRunScript = collectorRunPrefix + collectorStop + collectorRunSuffix

const previousCollectorRunScript = collectorRunPrefix + previousCollectorStop + collectorRunSuffix

// AttachSidecar installs the file collector in the existing workload Pod
// template. The platform DaemonSet continues to read the native Pod stdio.
func AttachSidecar(pod *corev1.PodSpec, uid types.UID, spec PolicySpec, options Options) error {
	if spec.Mode != "Sidecar" || uid == "" || len(spec.Files) == 0 {
		return fmt.Errorf("Sidecar mode requires file inputs and a policy UID")
	}
	if !validPipelineRegion(spec.SLS.Region) {
		return fmt.Errorf("Sidecar requires a supported SLS region")
	}
	if !collectorAccount.MatchString(options.AccountID) || !collectorImage.MatchString(options.SidecarImage) {
		return fmt.Errorf("Sidecar requires a platform SLS account UID and an image pinned by sha256 digest")
	}
	identity := PolicyIdentity(uid)
	configPath := "/etc/ilogtail/conf/" + spec.SLS.Region + "/ilogtail_config.json"
	knownVolumes := make(map[string]corev1.Volume, len(pod.Volumes))
	for _, volume := range pod.Volumes {
		knownVolumes[volume.Name] = volume
	}

	mounts := make([]corev1.VolumeMount, 0, len(spec.Files)+len(collectorRuntimeVolumes))
	for index, file := range spec.Files {
		if len(validation.IsDNS1123Label(file.Container)) != 0 {
			return fmt.Errorf("invalid file container in Sidecar scope")
		}
		dir := sidecarInputDir(index, file)
		if _, _, err := pipelineFilePath(dir, file.Pattern); err != nil {
			return err
		}
		name := FileVolumeName(index)
		volume := knownVolumes[name]
		if volume.EmptyDir == nil || volume.EmptyDir.Medium != corev1.StorageMediumMemory ||
			volume.EmptyDir.SizeLimit == nil || volume.EmptyDir.SizeLimit.Sign() <= 0 {
			return fmt.Errorf("Sidecar requires a bounded Memory emptyDir volume %q", name)
		}
		mounts = append(mounts, corev1.VolumeMount{Name: name, MountPath: dir, ReadOnly: true})
	}

	var runtimeVolumes []corev1.Volume
	runtimeCount := 0
	for _, storage := range collectorRuntimeVolumes {
		size := resource.MustParse(storage.size)
		volume := corev1.Volume{
			Name: storage.name, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
				Medium: corev1.StorageMediumMemory, SizeLimit: &size,
			}},
		}
		if existing, exists := knownVolumes[storage.name]; exists {
			if !equality.Semantic.DeepEqual(existing, volume) {
				return fmt.Errorf("volume name %q is reserved for LoongCollector", storage.name)
			}
			runtimeCount++
		}
		runtimeVolumes = append(runtimeVolumes, volume)
		mounts = append(mounts, corev1.VolumeMount{Name: storage.name, MountPath: storage.mount})
	}

	seed := corev1.Container{
		Name: SidecarSeedName, Image: options.SidecarImage, ImagePullPolicy: corev1.PullIfNotPresent,
		Command:                  []string{"/bin/bash", "-c", collectorSeedScript},
		Env:                      []corev1.EnvVar{{Name: "ALIYUN_LOGTAIL_CONFIG", Value: configPath}},
		SecurityContext:          collectorSecurity(),
		Resources:                collectorResources("50m", "448Mi", "500m", "640Mi"),
		TerminationMessagePath:   corev1.TerminationMessagePathDefault,
		TerminationMessagePolicy: corev1.TerminationMessageReadFile,
		VolumeMounts: []corev1.VolumeMount{
			{Name: "crolord-collector-install", MountPath: "/ack-memory-logs/seed-install"},
			{Name: "crolord-collector-config", MountPath: "/ack-memory-logs/seed-config"},
			{Name: "crolord-collector-tmp", MountPath: "/tmp"},
		},
	}
	restart := corev1.ContainerRestartPolicyAlways
	sidecar := corev1.Container{
		Name: SidecarContainerName, Image: options.SidecarImage, ImagePullPolicy: corev1.PullIfNotPresent,
		Command:                  []string{"/bin/bash", "-c", collectorRunScript},
		Env:                      collectorEnv(identity, options.AccountID, configPath),
		SecurityContext:          collectorSecurity(),
		Resources:                collectorResources("100m", "512Mi", "1000m", "1024Mi"),
		StartupProbe:             collectorProbe(5, 16),
		LivenessProbe:            collectorProbe(10, 3),
		TerminationMessagePath:   corev1.TerminationMessagePathDefault,
		TerminationMessagePolicy: corev1.TerminationMessageReadFile,
		RestartPolicy:            &restart,
		VolumeMounts:             mounts,
	}

	reserved := func(c corev1.Container) bool {
		return c.Name == SidecarContainerName || c.Name == SidecarSeedName
	}
	if slices.ContainsFunc(pod.Containers, reserved) {
		return fmt.Errorf("container name reserved for LogPolicy Sidecar")
	}
	seedIndex := slices.IndexFunc(pod.InitContainers, func(c corev1.Container) bool { return c.Name == SidecarSeedName })
	sidecarIndex := slices.IndexFunc(pod.InitContainers, func(c corev1.Container) bool { return c.Name == SidecarContainerName })
	if seedIndex >= 0 || sidecarIndex >= 0 || runtimeCount != 0 {
		if seedIndex < 0 || sidecarIndex != seedIndex+1 || runtimeCount != len(runtimeVolumes) ||
			!equality.Semantic.DeepEqual(seed, pod.InitContainers[seedIndex]) {
			return fmt.Errorf("existing LogPolicy Sidecar resources do not match the planned configuration")
		}
		if current := pod.InitContainers[sidecarIndex]; !equality.Semantic.DeepEqual(sidecar, current) {
			if !equality.Semantic.DeepEqual(previousCollector(sidecar), current) {
				return fmt.Errorf("existing LogPolicy Sidecar resources do not match the planned configuration")
			}
			pod.InitContainers[sidecarIndex] = sidecar
		}
		ensureCollectorGrace(pod)
		return nil
	}

	pod.Volumes = append(pod.Volumes, runtimeVolumes...)
	// The native sidecar starts after its seed, remains available to later
	// init containers, and stops after the regular workload containers.
	pod.InitContainers = append([]corev1.Container{seed, sidecar}, pod.InitContainers...)
	ensureCollectorGrace(pod)
	return nil
}

func ensureCollectorGrace(pod *corev1.PodSpec) {
	if pod.TerminationGracePeriodSeconds == nil || *pod.TerminationGracePeriodSeconds < collectorTerminationGrace {
		seconds := collectorTerminationGrace
		pod.TerminationGracePeriodSeconds = &seconds
	}
}

// Match the exact earlier generated Sidecar so an existing workload can receive
// the new drain configuration without accepting arbitrary managed field drift.
func previousCollector(sidecar corev1.Container) corev1.Container {
	sidecar.Command = []string{"/bin/bash", "-c", previousCollectorRunScript}
	sidecar.Env = slices.DeleteFunc(slices.Clone(sidecar.Env), func(value corev1.EnvVar) bool {
		return value.Name == collectorCheckpointEnv
	})
	return sidecar
}

func collectorSecurity() *corev1.SecurityContext {
	enabled, disabled := true, false
	root := int64(0)
	return &corev1.SecurityContext{
		ReadOnlyRootFilesystem:   &enabled,
		AllowPrivilegeEscalation: &disabled,
		RunAsNonRoot:             &disabled,
		RunAsUser:                &root,
		RunAsGroup:               &root,
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}, Add: []corev1.Capability{"DAC_OVERRIDE"}},
		SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

func collectorResources(cpuRequest, memoryRequest, cpuLimit, memoryLimit string) corev1.ResourceRequirements {
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpuRequest), corev1.ResourceMemory: resource.MustParse(memoryRequest)},
		Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpuLimit), corev1.ResourceMemory: resource.MustParse(memoryLimit)},
	}
}

func collectorProbe(period, failures int32) *corev1.Probe {
	return &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{
			Command: []string{collectorInit, "status"},
		}},
		PeriodSeconds: period, FailureThreshold: failures, TimeoutSeconds: 3, SuccessThreshold: 1,
	}
}

func collectorEnv(identity string, account, configPath string) []corev1.EnvVar {
	fields := []struct{ name, field string }{
		{"_pod_name_", "metadata.name"}, {"_pod_uid_", "metadata.uid"},
		{"_namespace_", "metadata.namespace"}, {"_node_name_", "spec.nodeName"},
	}
	env := []corev1.EnvVar{
		{Name: "ALIYUN_LOGTAIL_USER_ID", Value: account},
		{Name: "ALIYUN_LOGTAIL_USER_DEFINED_ID", Value: identity},
		{Name: "ALIYUN_LOGTAIL_CONFIG", Value: configPath},
		{Name: "ALIYUN_LOG_ENV_TAGS", Value: "_pod_name_|_pod_uid_|_namespace_|_node_name_"},
		{Name: "enable_full_drain_mode", Value: "true"},
		{Name: "LOONG_BUFFER_FILE_PATH", Value: collectorCache},
		{Name: "LOONG_CHECK_POINT_FILENAME", Value: collectorCache + "/file-checkpoint"},
		{Name: collectorCheckpointEnv, Value: "60"},
		{Name: "ALIYUN_LOGTAIL_CHECK_POINT_PATH", Value: collectorCache + "/file-checkpoint"},
		{Name: "LOONG_USER_CONFIG_FILE_PATH", Value: collectorCache + "/user_log_config.json"},
	}
	for _, field := range fields {
		env = append(env, corev1.EnvVar{
			Name: field.name, ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: field.field}},
		})
	}
	return env
}
