package autoattest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

const sampleBootID = "11111111-1111-4111-8111-111111111111"

const sampleMountInfo = `40 39 0:5 / / rw,relatime - overlay overlay rw
41 40 0:35 / /probe/cri ro,relatime master:9 - tmpfs tmpfs rw,size=262144k,nr_inodes=65536
42 40 0:36 / /probe/cache ro,relatime master:10 - tmpfs tmpfs rw,size=524288k,nr_inodes=65536
43 40 0:4 /swaps /probe/swaps ro,nosuid,nodev,noexec,relatime - proc proc rw
44 40 0:4 /sys/kernel/random/boot_id /probe/boot-id ro,nosuid,nodev,noexec,relatime - proc proc rw
`
const sampleSwaps = "Filename\t\t\t\tType\t\tSize\t\tUsed\t\tPriority\n"

func sampleProbeConfig() probeConfig {
	return probeConfig{
		nodeName: "us-west-1.192.0.2.19", podUID: "22222222-2222-4222-8222-222222222222",
		cacheHostPath: "/var/lib/kube-system-logtail-ds/checkpoint",
		criBytes:      256 << 20, cacheBytes: 512 << 20, criInodes: 65536, cacheInodes: 65536,
	}
}

func TestReadProbeConfig(t *testing.T) {
	base := sampleProbeConfig()
	env := map[string]string{
		"NODE_NAME": base.nodeName, "POD_UID": base.podUID, "CACHE_HOST_PATH": base.cacheHostPath,
	}
	read := func(key string) string { return env[key] }
	got, err := readProbeConfig(read)
	if got != base || err != nil {
		t.Fatalf("default probe config: %+v, %v", got, err)
	}
	env["CRI_MIB"], env["CACHE_INODES"] = "1024", "90000"
	config, err := readProbeConfig(read)
	if err != nil || config.criBytes != 1024<<20 || config.cacheInodes != 90000 {
		t.Fatalf("configured bounds: %+v, %v", config, err)
	}
	for _, invalid := range []string{"0", "-1", "garbage", "18446744073709551615"} {
		env["CRI_MIB"] = invalid
		if _, err := readProbeConfig(read); err == nil {
			t.Fatalf("accepted invalid size %q", invalid)
		}
	}
	env["CRI_MIB"], env["CACHE_HOST_PATH"] = "256", "/var/log/pods/nested"
	if _, err := readProbeConfig(read); err == nil {
		t.Fatal("accepted cache nested in the CRI mount")
	}
}

func TestInspectProbeRequiresTwoExactBoundedMounts(t *testing.T) {
	type testState struct {
		mountInfo, swaps, bootID string
		cri, cache               probeFilesystem
	}
	cases := []struct {
		name   string
		mutate func(*testState)
		ready  bool
	}{
		{name: "exact separate read-only binds", ready: true},
		{name: "missing exact mount", mutate: func(s *testState) {
			s.mountInfo = strings.Replace(s.mountInfo, probeCRI, "/probe", 1)
		}},
		{name: "writable cache mount", mutate: func(s *testState) {
			s.mountInfo = strings.Replace(s.mountInfo, "/probe/cache ro,", "/probe/cache rw,", 1)
		}},
		{name: "wrong filesystem", mutate: func(s *testState) {
			s.mountInfo = strings.Replace(s.mountInfo, "- tmpfs tmpfs", "- ext4 /dev/sda", 1)
		}},
		{name: "tmpfs subtree", mutate: func(s *testState) {
			s.mountInfo = strings.Replace(s.mountInfo, "/ /probe/cache", "/subdir /probe/cache", 1)
		}},
		{name: "same filesystem mounted twice", mutate: func(s *testState) {
			s.mountInfo = strings.Replace(s.mountInfo, "0:36", "0:35", 1)
			s.cache.device = s.cri.device
		}},
		{name: "stacked mount", mutate: func(s *testState) {
			s.mountInfo += "45 42 0:99 / /probe/cache ro - tmpfs tmpfs rw\n"
		}},
		{name: "device changed while probing", mutate: func(s *testState) { s.cri.device = "0:95" }},
		{name: "incorrect byte cap", mutate: func(s *testState) { s.cache.bytes++ }},
		{name: "incorrect inode cap", mutate: func(s *testState) { s.cri.inodes++ }},
		{name: "active swap", mutate: func(s *testState) { s.swaps += "/dev/zram0 partition 800 0 100\n" }},
		{name: "malformed swap list", mutate: func(s *testState) { s.swaps = "\n" }},
		{name: "swaps file not on procfs", mutate: func(s *testState) {
			s.mountInfo = strings.Replace(s.mountInfo, "/swaps /probe/swaps", "/not-swaps /probe/swaps", 1)
		}},
		{name: "boot file not host proc bind", mutate: func(s *testState) {
			s.mountInfo = strings.Replace(s.mountInfo, "/probe/boot-id ro,", "/probe/boot-id rw,", 1)
		}},
		{name: "invalid boot ID", mutate: func(s *testState) { s.bootID = "other input" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config := sampleProbeConfig()
			state := testState{
				mountInfo: sampleMountInfo, swaps: sampleSwaps, bootID: sampleBootID + "\n",
				cri:   probeFilesystem{device: "0:35", bytes: config.criBytes, inodes: config.criInodes},
				cache: probeFilesystem{device: "0:36", bytes: config.cacheBytes, inodes: config.cacheInodes},
			}
			if tc.mutate != nil {
				tc.mutate(&state)
			}
			read := func(path string) ([]byte, error) {
				switch path {
				case probeMountInfo:
					return []byte(state.mountInfo), nil
				case probeSwaps:
					return []byte(state.swaps), nil
				case probeBootID:
					return []byte(state.bootID), nil
				default:
					return nil, fmt.Errorf("unexpected file read at %q", path)
				}
			}
			statfs := func(path string) (probeFilesystem, error) {
				switch path {
				case probeCRI:
					return state.cri, nil
				case probeCache:
					return state.cache, nil
				default:
					return probeFilesystem{}, errors.New("unexpected mount path")
				}
			}
			bootID, err := inspectProbe(config, read, statfs)
			if tc.ready {
				if bootID != sampleBootID || err != nil {
					t.Fatalf("boot ID %q, error %v", bootID, err)
				}
			} else if bootID != "" || err == nil {
				t.Fatalf("invalid probe returned boot ID %q, error %v", bootID, err)
			}
		})
	}
}

func TestRunProbeEmitsInvalidSampleOnBadConfig(t *testing.T) {
	base := sampleProbeConfig()
	t.Setenv("NODE_NAME", base.nodeName)
	t.Setenv("POD_UID", base.podUID)
	t.Setenv("CACHE_HOST_PATH", base.cacheHostPath)
	t.Setenv("CACHE_MIB", "0")
	before := time.Now()
	var out bytes.Buffer
	if err := RunProbe(context.Background(), &out); err == nil {
		t.Fatal("accepted a bad capacity configuration")
	}
	if strings.Count(out.String(), "\n") != 1 {
		t.Fatalf("expected one JSON log line, got %q", out.String())
	}
	var proof Proof
	if err := json.NewDecoder(&out).Decode(&proof); err != nil {
		t.Fatal(err)
	}
	if proof.Version != 1 || proof.Ready || proof.BootID != "" || proof.NodeName != base.nodeName ||
		proof.PodUID != base.podUID || proof.CachePath != base.cacheHostPath || proof.CheckedAt.Before(before) {
		t.Fatalf("unexpected invalid proof %+v", proof)
	}
}
