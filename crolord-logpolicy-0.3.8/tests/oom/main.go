package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	address     = "127.0.0.1:18081"
	logfile     = "/probe-output/probe.log"
	memoryLimit = 32 * 1024 * 1024
	tmpfsMagic  = 0x01021994
)

var validMarker = regexp.MustCompile(`^crolordoom[0-9]{10,30}[pc]$`)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 1 && args[0] == "serve" {
		return serve()
	}
	if len(args) == 1 && args[0] == "ping" {
		return request("ping")
	}
	if len(args) != 2 || !validMarker.MatchString(args[1]) {
		return fmt.Errorf("expected serve, ping, write/crash/verify with a test marker")
	}
	switch args[0] {
	case "write", "crash":
		return request(strings.Join(args, " "))
	case "verify":
		return verifyFile(args[1])
	default:
		return fmt.Errorf("unknown action %q", args[0])
	}
}

func request(command string) error {
	conn, err := net.DialTimeout("tcp4", address, 2*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(conn, command); err != nil {
		return err
	}
	reply, err := bufio.NewReader(io.LimitReader(conn, 256)).ReadString('\n')
	if err != nil {
		return err
	}
	if reply != "OK\n" {
		return fmt.Errorf("probe refused request: %s", strings.TrimSpace(reply))
	}
	return nil
}

func serve() error {
	listener, err := net.Listen("tcp4", address)
	if err != nil {
		return err
	}
	defer listener.Close()
	for {
		conn, err := listener.Accept()
		if err != nil {
			return err
		}
		crash, err := handle(conn)
		if err != nil {
			fmt.Fprintln(conn, err)
		} else {
			fmt.Fprintln(conn, "OK")
		}
		conn.Close()
		if crash {
			// Give the kubectl exec process time to exit before the main
			// process approaches its own cgroup ceiling.
			time.Sleep(150 * time.Millisecond)
			fmt.Fprintln(os.Stderr, exhaustCgroup())
		}
	}
}

func handle(conn net.Conn) (bool, error) {
	if err := conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
		return false, err
	}
	command, err := bufio.NewReader(io.LimitReader(conn, 128)).ReadString('\n')
	if err != nil {
		return false, err
	}
	fields := strings.Fields(command)
	if len(fields) == 1 && fields[0] == "ping" {
		return false, nil
	}
	if len(fields) != 2 || !validMarker.MatchString(fields[1]) {
		return false, fmt.Errorf("invalid request")
	}
	crash := fields[0] == "crash"
	if crash {
		if err := checkCgroupLimit(); err != nil {
			return false, err
		}
	} else if fields[0] != "write" {
		return false, fmt.Errorf("unknown request")
	}
	if err := emit(fields[1]); err != nil {
		return false, err
	}
	return crash, nil
}

func emit(marker string) error {
	if err := verifyTmpfs(filepath.Dir(logfile)); err != nil {
		return err
	}
	file, err := os.OpenFile(logfile, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := fmt.Fprintln(file, marker+"file")
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	if _, err := fmt.Fprintln(os.Stdout, marker+"stdout"); err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stderr, marker+"stderr")
	return err
}

func verifyFile(marker string) error {
	if err := verifyTmpfs(filepath.Dir(logfile)); err != nil {
		return err
	}
	file, err := os.Open(logfile)
	if err != nil {
		return err
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		if scanner.Text() == marker+"file" {
			fmt.Printf("tmpfs %s %s\n", logfile, scanner.Text())
			return nil
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return fmt.Errorf("marker %q not found in %s", marker+"file", logfile)
}

func verifyTmpfs(directory string) error {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(directory, &stat); err != nil {
		return err
	}
	if stat.Type != tmpfsMagic {
		return fmt.Errorf("%s is not tmpfs", directory)
	}
	return nil
}

func checkCgroupLimit() error {
	memberships, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(memberships), "\n") {
		fields := strings.SplitN(line, ":", 3)
		if len(fields) != 3 {
			continue
		}
		var root, filename string
		switch {
		case fields[0] == "0" && fields[1] == "":
			root, filename = "/sys/fs/cgroup", "memory.max"
		case strings.Contains(","+fields[1]+",", ",memory,"):
			root, filename = "/sys/fs/cgroup/memory", "memory.limit_in_bytes"
		default:
			continue
		}
		membership := strings.TrimPrefix(filepath.Clean("/"+fields[2]), "/")
		value, err := os.ReadFile(filepath.Join(root, membership, filename))
		if os.IsNotExist(err) && membership != "" {
			// Some runtimes mount just this process's cgroup at the root.
			value, err = os.ReadFile(filepath.Join(root, filename))
		}
		if err != nil {
			return err
		}
		limit, err := strconv.ParseUint(strings.TrimSpace(string(value)), 10, 64)
		if err != nil || limit != memoryLimit {
			return fmt.Errorf("refusing allocation without an exact %d-byte cgroup memory limit", memoryLimit)
		}
		return nil
	}
	return fmt.Errorf("no supported memory cgroup found; refusing allocation")
}

func exhaustCgroup() error {
	const chunk = 4 * 1024 * 1024
	var segments [][]byte
	defer func() {
		for _, segment := range segments {
			_ = syscall.Munmap(segment)
		}
	}()
	for total := 0; total < 2*memoryLimit; total += chunk {
		segment, err := syscall.Mmap(-1, 0, chunk, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_PRIVATE|syscall.MAP_ANON)
		if err != nil {
			return fmt.Errorf("mmap failed before a cgroup OOM: %w", err)
		}
		segments = append(segments, segment)
		for offset := 0; offset < len(segment); offset += os.Getpagesize() {
			segment[offset] = 1
		}
	}
	return fmt.Errorf("process survived the bounded memory allocation without a cgroup OOM")
}
