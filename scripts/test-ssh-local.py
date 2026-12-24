#!/usr/bin/env python3
"""可选真实 SSH 验收：临时密钥、127.0.0.1 高端口，不接触生产服务器。"""

import getpass
import json
import pathlib
import shlex
import socket
import subprocess
import tempfile
import time


def main() -> None:
    cli = pathlib.Path("output/whos-typing-cli").resolve()
    work = cli.parent
    with tempfile.TemporaryDirectory(prefix=".wt-local-", dir=work) as tmp:
        directory = pathlib.Path(tmp)
        for name in ("host", "client"):
            subprocess.run(
                [
                    "ssh-keygen",
                    "-q",
                    "-t",
                    "ed25519",
                    "-N",
                    "",
                    "-f",
                    str(directory / name),
                ],
                check=True,
                timeout=20,
            )
        with socket.socket() as listener:
            listener.bind(("127.0.0.1", 0))
            port = listener.getsockname()[1]
        (directory / "sshd").write_text(
            f"ListenAddress 127.0.0.1\nPort {port}\nHostKey {directory}/host\n"
            f"PidFile {directory}/pid\nAuthorizedKeysFile {directory}/client.pub\n"
            "StrictModes no\nPasswordAuthentication no\nKbdInteractiveAuthentication no\n"
            f"UsePAM no\nAllowUsers {getpass.getuser()}\n"
            f"SetEnv HOME={directory} ZDOTDIR={directory} BASH_ENV=/dev/null ENV=/dev/null\n"
        )
        key = (directory / "host.pub").read_text().split()
        (directory / "known_hosts").write_text(
            f"[127.0.0.1]:{port} {key[0]} {key[1]}\n"
        )
        (directory / "config").write_text(
            f"Host wt-fixture\n HostName 127.0.0.1\n Port {port}\n"
            f" User {getpass.getuser()}\n IdentityFile {directory}/client\n"
            f" IdentitiesOnly yes\n UserKnownHostsFile {directory}/known_hosts\n"
        )
        base = [str(cli), "ssh", "--config", str(directory / "config")]

        def call(*args: str) -> subprocess.CompletedProcess[str]:
            return subprocess.run(
                base + list(args),
                check=False,
                capture_output=True,
                text=True,
                timeout=20,
            )

        with (directory / "log").open("w+") as log:
            server = subprocess.Popen(
                ["/usr/sbin/sshd", "-D", "-e", "-f", str(directory / "sshd")],
                stdout=log,
                stderr=log,
            )
            try:
                for _ in range(30):
                    if server.poll() is not None:
                        log.seek(0)
                        raise RuntimeError(log.read())
                    try:
                        with socket.create_connection(("127.0.0.1", port), 0.1):
                            break
                    except OSError:
                        time.sleep(0.1)
                else:
                    raise RuntimeError("临时 SSH 服务未就绪")

                result = call("connect", "wt-fixture")
                assert result.returncode == 0, result.stderr
                first = json.loads(result.stdout)
                assert first["connected"]

                def master_status() -> str:
                    return subprocess.run(
                        [
                            "/usr/bin/ssh",
                            "-F",
                            str(directory / "config"),
                            "-S",
                            first["socket"],
                            "-O",
                            "check",
                            "wt-fixture",
                        ],
                        capture_output=True,
                        text=True,
                        check=True,
                        timeout=10,
                    ).stderr

                first_master = master_status()
                result = call("connect", "wt-fixture")
                assert result.returncode == 0, result.stderr
                assert json.loads(result.stdout)["socket"] == first["socket"]
                assert master_status() == first_master, "重复 connect 更换了 master"
                result = call(
                    "run",
                    "wt-fixture",
                    "printf 'remote-ok'; printf 'remote-err' >&2; exit 7",
                )
                assert (result.returncode, result.stdout, result.stderr) == (
                    7,
                    "remote-ok",
                    "remote-err",
                ), result
                result = call("status", "wt-fixture")
                status = json.loads(result.stdout)
                assert status["scope"] == "ssh_transport" and "identity" not in status
                observed = call("run", "wt-fixture", "hostname")
                assert observed.returncode == 0, observed.stderr
                hostname = observed.stdout.strip()
                counter = directory / "counter"
                counter.write_text("0")
                marker = f"printf unexpected > {shlex.quote(str(counter))}"
                for expected in ("no-such-host.invalid", "192.0.2.55"):
                    result = call(
                        "run", "--expect-host", expected, "wt-fixture", marker
                    )
                    assert result.returncode != 0 and expected in result.stderr, result
                    assert counter.read_text() == "0"
                for expected in (
                    hostname.upper(),
                    hostname.split(".")[0],
                    "127.0.0.1",
                    "::1",
                ):
                    result = call(
                        "run",
                        "--expect-host",
                        expected,
                        "wt-fixture",
                        "printf 'guarded'; printf 'diagnostic' >&2; exit 7",
                    )
                    assert (result.returncode, result.stdout, result.stderr) == (
                        7,
                        "guarded",
                        "diagnostic",
                    ), result
                result = call(
                    "run",
                    "wt-fixture",
                    "--expect-host",
                    "127.0.0.1",
                    "printf alternate",
                )
                assert (result.returncode, result.stdout) == (0, "alternate"), result
                assert counter.read_text() == "0"
                result = call("disconnect", "wt-fixture")
                assert result.returncode == 0, result.stderr
                assert not json.loads(result.stdout)["connected"]
                result = call("run", "wt-fixture", "echo must-not-run")
                assert result.returncode != 0 and "must-not-run" not in result.stdout
                result = call("run", "--expect-host", hostname, "wt-fixture", marker)
                assert result.returncode != 0 and counter.read_text() == "0"
                print(
                    "PASS: connect, same master, stdout/stderr/exit, host and IP guards, zero rejected executions, disconnect, fail closed"
                )
            finally:
                try:
                    call("disconnect", "wt-fixture")
                finally:
                    server.terminate()
                    try:
                        server.wait(timeout=5)
                    except subprocess.TimeoutExpired:
                        server.kill()
                        server.wait(timeout=5)


if __name__ == "__main__":
    main()
