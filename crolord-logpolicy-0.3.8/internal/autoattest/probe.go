package autoattest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	probeCRI       = "/probe/cri"
	probeCache     = "/probe/cache"
	probeSwaps     = "/probe/swaps"
	probeBootID    = "/probe/boot-id"
	probeMountInfo = "/proc/self/mountinfo"
	probeInterval  = 20 * time.Second
)

var (
	probeIDPattern   = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	probePathPattern = regexp.MustCompile(`^/var/(lib|log)/[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)*$`)
)

type probeConfig struct {
	nodeName, podUID, cacheHostPath string
	criBytes, cacheBytes            uint64
	criInodes, cacheInodes          uint64
}

type probeMount struct {
	device, root, filesystem string
	readOnly                 bool
}

type probeFilesystem struct {
	device        string
	bytes, inodes uint64
}

// RunProbe samples only mount metadata and the two host proc-file binds. A
// fresh invalid sample supersedes a successful sample when a check fails.
func RunProbe(ctx context.Context, stdout io.Writer) error {
	config, configErr := readProbeConfig(os.Getenv)
	encoder := json.NewEncoder(stdout)
	if configErr != nil {
		proof := probeProof(config, "", time.Now())
		proof.Reason = configErr.Error()
		if err := encoder.Encode(proof); err != nil {
			return err
		}
		return configErr
	}

	ticker := time.NewTicker(probeInterval)
	defer ticker.Stop()
	for {
		bootID, checkErr := inspectProbe(config, os.ReadFile, probeStatfs)
		proof := probeProof(config, bootID, time.Now())
		if checkErr != nil {
			proof.Reason = checkErr.Error()
		}
		if err := encoder.Encode(proof); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func probeProof(config probeConfig, bootID string, now time.Time) Proof {
	return Proof{
		Version: 1, NodeName: config.nodeName, PodUID: config.podUID, CachePath: config.cacheHostPath,
		BootID: bootID, CheckedAt: now.UTC(), Ready: bootID != "",
	}
}

func readProbeConfig(getenv func(string) string) (probeConfig, error) {
	config := probeConfig{
		nodeName: getenv("NODE_NAME"), podUID: getenv("POD_UID"), cacheHostPath: getenv("CACHE_HOST_PATH"),
	}
	if len(validation.IsDNS1123Subdomain(config.nodeName)) != 0 || !probeIDPattern.MatchString(config.podUID) {
		return config, fmt.Errorf("probe requires a Kubernetes node name and Pod UID")
	}
	if !probePathPattern.MatchString(config.cacheHostPath) || path.Clean(config.cacheHostPath) != config.cacheHostPath ||
		config.cacheHostPath == "/var/log/pods" || strings.HasPrefix(config.cacheHostPath, "/var/log/pods/") {
		return config, fmt.Errorf("invalid probe cache host path")
	}
	settings := []struct {
		env      string
		factor   uint64
		defaults uint64
		target   *uint64
	}{
		{"CRI_MIB", 1 << 20, 256, &config.criBytes},
		{"CACHE_MIB", 1 << 20, 512, &config.cacheBytes},
		{"CRI_INODES", 1, 65536, &config.criInodes},
		{"CACHE_INODES", 1, 65536, &config.cacheInodes},
	}
	for _, setting := range settings {
		value := setting.defaults
		if raw := getenv(setting.env); raw != "" {
			parsed, err := strconv.ParseUint(raw, 10, 64)
			if err != nil || parsed == 0 || parsed > math.MaxUint64/setting.factor {
				return config, fmt.Errorf("invalid positive limit in %s", setting.env)
			}
			value = parsed
		}
		*setting.target = value * setting.factor
	}
	return config, nil
}

func inspectProbe(config probeConfig, readFile func(string) ([]byte, error), statfs func(string) (probeFilesystem, error)) (string, error) {
	info, err := readFile(probeMountInfo)
	if err != nil {
		return "", err
	}
	mounts, err := readProbeMounts(bytes.NewReader(info))
	if err != nil {
		return "", err
	}
	expected := []struct {
		mountPath, root, filesystem string
	}{
		{probeCRI, "/", "tmpfs"},
		{probeCache, "/", "tmpfs"},
		{probeSwaps, "/swaps", "proc"},
		{probeBootID, "/sys/kernel/random/boot_id", "proc"},
	}
	for _, entry := range expected {
		mount, found := mounts[entry.mountPath]
		if !found || mount.root != entry.root || mount.filesystem != entry.filesystem || !mount.readOnly {
			return "", fmt.Errorf("probe requires an exact read-only %s mount at %s", entry.filesystem, entry.mountPath)
		}
	}
	if mounts[probeCRI].device == mounts[probeCache].device {
		return "", fmt.Errorf("CRI logs and cache must use separate tmpfs devices")
	}

	limits := []struct {
		mountPath     string
		bytes, inodes uint64
	}{
		{probeCRI, config.criBytes, config.criInodes},
		{probeCache, config.cacheBytes, config.cacheInodes},
	}
	for _, limit := range limits {
		filesystem, err := statfs(limit.mountPath)
		if err != nil {
			return "", err
		}
		if filesystem.device != mounts[limit.mountPath].device || filesystem.bytes != limit.bytes ||
			filesystem.inodes != limit.inodes {
			return "", fmt.Errorf("probe did not find the configured tmpfs limits at %s", limit.mountPath)
		}
	}

	swaps, err := readFile(probeSwaps)
	if err != nil {
		return "", err
	}
	header, entries, _ := strings.Cut(strings.TrimSpace(string(swaps)), "\n")
	if strings.Join(strings.Fields(header), " ") != "Filename Type Size Used Priority" ||
		strings.TrimSpace(entries) != "" {
		return "", fmt.Errorf("probe requires a valid host swap list with no active swap")
	}
	boot, err := readFile(probeBootID)
	if err != nil {
		return "", err
	}
	bootID := strings.TrimSpace(string(boot))
	if !probeIDPattern.MatchString(bootID) {
		return "", fmt.Errorf("invalid host boot ID")
	}
	return bootID, nil
}

func readProbeMounts(r io.Reader) (map[string]probeMount, error) {
	mounts := make(map[string]probeMount, 4)
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 6 {
			return nil, fmt.Errorf("malformed mountinfo line")
		}
		switch fields[4] {
		case probeCRI, probeCache, probeSwaps, probeBootID:
			mountPath := fields[4]
			separator := slices.Index(fields[6:], "-")
			if separator < 0 || len(fields) < separator+10 {
				return nil, fmt.Errorf("malformed mountinfo entry at %s", mountPath)
			}
			if _, duplicate := mounts[mountPath]; duplicate {
				return nil, fmt.Errorf("overlapping mounts at %s", mountPath)
			}
			mounts[mountPath] = probeMount{
				device: fields[2], root: fields[3], filesystem: fields[separator+7],
				readOnly: strings.Contains(","+fields[5]+",", ",ro,"),
			}
		}
	}
	return mounts, scanner.Err()
}

func probeStatfs(path string) (probeFilesystem, error) {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return probeFilesystem{}, err
	}
	defer unix.Close(fd)

	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return probeFilesystem{}, err
	}
	var filesystem unix.Statfs_t
	if err := unix.Fstatfs(fd, &filesystem); err != nil {
		return probeFilesystem{}, err
	}
	blockSize := uint64(filesystem.Frsize)
	if filesystem.Type != unix.TMPFS_MAGIC || filesystem.Frsize <= 0 ||
		filesystem.Blocks == 0 || filesystem.Blocks > math.MaxUint64/blockSize || filesystem.Files == 0 {
		return probeFilesystem{}, fmt.Errorf("probe did not find bounded tmpfs at %s", path)
	}
	return probeFilesystem{
		device: fmt.Sprintf("%d:%d", unix.Major(stat.Dev), unix.Minor(stat.Dev)),
		bytes:  filesystem.Blocks * blockSize, inodes: filesystem.Files,
	}, nil
}
