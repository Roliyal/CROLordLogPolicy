#!/usr/bin/env python3
"""Exercise the example's exact NGINX routes on the local host only."""

import argparse
from pathlib import Path
import re
import socket
import subprocess
import tempfile
import time


def run(args):
    return subprocess.check_output(args, text=True, stderr=subprocess.STDOUT).strip()


def config_source():
    yaml = Path(__file__).with_name("nginx.yaml").read_text(encoding="utf-8")
    data = yaml.split("  nginx.conf: |\n", 1)[1].split("\n---\n", 1)[0]
    return "\n".join(line[4:] if line.startswith("    ") else line for line in data.splitlines())


def curl(port, path):
    return run(["curl", "--noproxy", "*", "-fsS", "--max-time", "3", "-o", "/dev/null",
                "-w", "%{http_code}", f"http://127.0.0.1:{port}{path}"])


def test_phase(nginx, phase, evidence_dir):
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    with tempfile.TemporaryDirectory(prefix=f"nginx-{phase}-") as run_dir, tempfile.TemporaryDirectory(
            prefix=f"nginx-{phase}-files-", dir=evidence_dir) as log_dir:
        work = Path(run_dir)
        log_dir = str(Path(log_dir).resolve())
        (work / "logs").mkdir()
        cfg = config_source().replace("listen 8080;", f"listen 127.0.0.1:{port};")
        cfg = re.sub(r"/tmp/(nginx-[\w-]+(?:\.pid)?)", rf"{run_dir}/\1", cfg)
        cfg = cfg.replace("/var/log/nginx-demo/", log_dir + "/")
        (work / "nginx.conf").write_text(cfg, encoding="utf-8")
        command = [nginx, "-p", run_dir + "/", "-c", "nginx.conf"]
        run(command + ["-t"])
        print(f"[{phase}] nginx -t · passed")
        filesystem = run(["stat", "-f", "-c", "%T", log_dir])
        print(f"[{phase}] stat -f -c %T <log-dir> · {filesystem}")
        if (filesystem == "tmpfs") != (phase == "after"):
            raise RuntimeError("unsupported local filesystem layout for this comparison")

        with (work / "stdout").open("w") as stdout, (work / "stderr").open("w") as stderr:
            child = subprocess.Popen(command + ["-g", "daemon off;"], stdout=stdout, stderr=stderr)
            try:
                for _ in range(20):
                    try:
                        if curl(port, "/healthz") == "200":
                            break
                    except subprocess.CalledProcessError:
                        time.sleep(0.1)
                else:
                    raise RuntimeError("local NGINX failed to start")
                for stream in ("stdout", "stderr", "file"):
                    marker = f"nginxlocal-{phase}-{stream}"
                    path = f"/{stream}?marker={marker}"
                    response = curl(port, path)
                    if response != "200":
                        raise RuntimeError(f"unexpected HTTP status {response}")
                    print(f"GET {path} · HTTP {response}")
            finally:
                child.terminate()
                child.wait(timeout=5)

        for stream in ("stdout", "stderr", "file"):
            path = Path(log_dir) / "access.log" if stream == "file" else work / stream
            found = [line for line in path.read_text(encoding="utf-8").splitlines()
                     if line.strip() == f"nginxlocal-{phase}-{stream}"]
            if len(found) != 1:
                raise RuntimeError(f"expected exactly one {phase} {stream} marker")
            print(f"{stream}> {found[0]}")
        print()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--nginx", default="nginx")
    parser.add_argument("--before-dir", default=".")
    parser.add_argument("--after-dir", default="/dev/shm")
    args = parser.parse_args()
    print("Local NGINX smoke test · loopback HTTP · no ACK/SLS query")
    print(run([args.nginx, "-v"]))
    test_phase(args.nginx, "before", args.before_dir)
    test_phase(args.nginx, "after", args.after_dir)


if __name__ == "__main__":
    main()
