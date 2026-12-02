"""Retry temporary OAuth transport failures on read-only Alibaba Cloud calls."""

import re
import subprocess
import sys
import time


RETRY_DELAYS = (2, 5, 0)
OAUTH_HOST = re.compile(r"\b(?:request to |https://)(oauth\.(?:aliyun\.com|alibabacloud\.com))(?=[/:\s\"])")
DENIAL = re.compile(r"\b(?:accessdenied|forbidden|unauthorized|invalid[_ -]grant|invalid[_ -]client|"
                    r"x509|certificate verify failed|invalidaccesstoken|signaturedoesnotmatch)\b", re.I)
TEMPORARY_FAILURES = (
    (re.compile(r"connection reset by peer", re.I), "连接被重置"),
    (re.compile(r"i/o timeout|TLS handshake timeout|context deadline exceeded", re.I), "连接超时"),
    (re.compile(r"connection refused|network is unreachable|temporary failure in name resolution", re.I), "网络连接失败"),
)


class OAuthConnectionError(RuntimeError):
    """The CLI could not reach its configured OAuth service."""


def oauth_transport_failure(result):
    output = result.stderr + "\n" + result.stdout
    if DENIAL.search(output):
        return None
    for line in output.splitlines():
        endpoint = OAUTH_HOST.search(line)
        if endpoint:
            for network_error, message in TEMPORARY_FAILURES:
                if network_error.search(line):
                    return endpoint.group(1), message
    return None


def run_read(argv, action, *, timeout, env=None):
    for attempt, delay in enumerate(RETRY_DELAYS, 1):
        result = subprocess.run(argv, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                                stderr=subprocess.PIPE, universal_newlines=True, timeout=timeout, env=env)
        failure = oauth_transport_failure(result) if result.returncode else None
        if not failure:
            return result
        host, reason = failure
        if not delay:
            raise OAuthConnectionError("{}失败 · OAuth {}:443 {}（已尝试 {} 次）。"
                                       "请恢复运行主机到该地址的 HTTPS 连通性后重跑。".format(
                                           action, host, reason, attempt))
        print("OAuth {}:443 {}，{} 秒后重试。".format(host, reason, delay), file=sys.stderr, flush=True)
        time.sleep(delay)
