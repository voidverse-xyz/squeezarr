"""Continuous synthetic catalog, storage outage, restart and encoding exercise."""

import argparse
import json
import os
from pathlib import Path
import secrets
import shutil
import signal
import subprocess
import time


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def check_space():
    require(shutil.disk_usage("/").free >= 1280 * 1024**2, "Low disk space, stopping lab")


def wait_for(probe, description, timeout=90):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        check_space()
        result = probe()
        if result:
            return result
        time.sleep(1)
    raise TimeoutError(description)


def docker(*args, body=None, env=None, timeout=60):
    result = subprocess.run(
        ["docker", *args], capture_output=True, text=True, input=body,
        env=env, timeout=timeout,
    )
    if result.returncode:
        raise RuntimeError(f"{args[0]} exited {result.returncode}")
    return result.stdout.strip()


class Lab:
    def __init__(self, recovery=False):
        self.recovery = recovery
        self.overrides = ["compose.recovery.yaml"] if recovery else []
        self.project = "squeezarr-soak-" + secrets.token_hex(8)
        self.compose_file = Path(__file__).resolve().parents[2] / "compose.lab.yaml"
        # Ignore ambient Compose profiles, files and project settings. No shell
        # interpolation of credentials and no inspection payloads on stdout.
        self.env = {k: v for k, v in os.environ.items() if not k.startswith("COMPOSE_")}
        self.env["SQUEEZARR_RUNNER_TOKEN"] = secrets.token_urlsafe(32)
        self.started = time.monotonic()
        self.monitor = ""
        self.original = ""
        self.restarts = 0
        self.holds = 0
        self.samples = []

    def compose(self, *args):
        files = ["-f", str(self.compose_file)]
        for name in self.overrides:
            files.extend(["-f", str(Path(__file__).with_name(name))])
        return docker("compose", "--env-file", "/dev/null", "-p", self.project,
                      *files, *args, env=self.env, timeout=120)

    def validate(self):
        check_space()
        config = json.loads(self.compose("config", "--format", "json"))
        require(set(config["services"]) == {"monitor", "fixture"}, "Unexpected lab services")
        for service in config["services"].values():
            require(service["network_mode"] == "none" and not service.get("ports"), "Network not isolated")
            require(service["image"] == "squeezarr-v2:lab" and service["user"] == "1000:1000", "Unexpected image or user")
            require(all(v["type"] == "volume" for v in service["volumes"]), "Only named volumes allowed")
        for item in config["volumes"].values():
            require(item["name"].startswith(self.project + "_") and not item.get("external"), "Unexpected volume")
            require(not item.get("driver_opts"), "Volume driver options are not allowed")

    def setup(self):
        self.validate()
        self.compose("up", "-d", "--no-build")
        spec = self.attach_monitor()
        self.original = self.source_digest()
        self.ready()
        initial = self.api("system")
        mode = "controlled" if self.recovery else "adjacent"
        require(initial["paused"] and initial["publication"] == mode, "Unexpected initial policy")
        require(initial["workers"][0]["name"] == "synthetic-soak", "Unexpected worker")
        print(f"START {self.project} image={spec['Image'][:19]}", flush=True)

    def attach_monitor(self):
        self.monitor = self.compose("ps", "-q", "monitor")
        require(len(self.monitor) == 64, "Missing lab monitor")
        spec = json.loads(docker("inspect", self.monitor))[0]
        require(spec["Config"]["Labels"]["com.docker.compose.project"] == self.project, "Not a lab monitor")
        require(spec["HostConfig"]["NetworkMode"] == "none", "Monitor requires full isolation")
        mounts = {m["Destination"]: m["Name"] for m in spec["Mounts"] if m["Type"] == "volume"}
        require(mounts == {"/config": self.project + "_state", "/data": self.project + "_library"}, "Wrong storage")
        return spec

    def ready(self):
        def checked():
            try:
                report = self.api("system")
            except (RuntimeError, ValueError):
                return False
            return report["workers"][0]["status"] == "idle" and report["roots"][0]["status"] in ("healthy", "recovering")
        wait_for(checked, "monitor readiness")

    def api(self, route, method="GET", payload=None, revision=None):
        data = "" if payload is None else json.dumps(payload, ensure_ascii=True)
        match = "" if revision is None else f'If-Match: "{revision}"\r\n'
        request = (
            f"{method} /api/v2/{route} HTTP/1.0\r\nHost: localhost\r\n"
            f"Idempotency-Key: {secrets.token_hex(16)}\r\n{match}"
            f"Content-Type: application/json\r\nContent-Length: {len(data)}\r\n\r\n{data}"
        )
        response = docker("exec", "-i", self.monitor, "/bin/bash", "-ec",
                          "exec 3<>/dev/tcp/127.0.0.1/3000; cat >&3; cat <&3",
                          body=request, timeout=10)
        result = json.loads(response.partition("\n\n")[2])
        require(result["success"], f"{method} {route} failed: {result['output']}")
        return result["data"]

    def source_digest(self):
        return docker("exec", self.monitor, "sha256sum", "/data/fixture.mkv").split()[0]

    def sample(self):
        # Observe the monitor after settlement, excluding FFmpeg and diagnostics.
        values = docker("exec", self.monitor, "/bin/sh", "-ec", """
          for proc in /proc/[0-9]*; do
              [ "$(cat "$proc/comm" 2>/dev/null)" = squeezarr ] || continue
              awk '/^VmRSS:/ {print $2}' "$proc/status"
              ls -1 "$proc/fd" | wc -l
              exit 0
          done
          exit 1
        """)
        kib, descriptors = map(int, values.split())
        self.samples.append((kib, descriptors))
        return f"rssMiB={kib/1024:.1f} fds={descriptors}"

    def outage(self):
        move = ["exec", self.monitor, "mv"]
        marker = "/data/.squeezarr-root"
        hidden = marker + ".offline"
        docker(*move, marker, hidden)
        try:
            status = self.api("roots/media/check", "POST", {})
            require(status["status"] == "held", "Missing marker not held")
            self.api("processing", "PUT", {"paused": False})
            time.sleep(2)
            require(self.api("jobs?status=running")["total"] == 0, "Job escaped hold")
            self.api("processing", "PUT", {"paused": True})
        finally:
            docker(*move, hidden, marker)
        first = self.api("roots/media/check", "POST", {})
        require(first["status"] == "recovering", "Storage resumed on first sample")
        time.sleep(11)
        second = self.api("roots/media/check", "POST", {})
        require(second["status"] in ("healthy", "recovering"), "Healthy marker still held")
        self.holds += 1

    def test_recreation(self):
        require(self.recovery and self.api("system")["retentionDays"] == 2, "Wrong recovery policy")
        self.run_cycle(1)
        file_id = self.api("files")["items"][0]["id"]

        def details():
            return self.api("files/" + file_id)

        def mount():
            return docker("exec", self.monitor, "awk", '$5=="/data" {print $1}', "/proc/self/mountinfo")

        before = details()
        adjacent = before["results"][0]
        require(adjacent["canReplace"], "Missing eligible synthetic output")
        self.api("results/" + adjacent["id"] + "/replace", "POST",
                 {"fileId": file_id}, before["file"]["revision"])
        wait_for(lambda: any(item["canRollback"] for item in details()["results"]), "Retained replacement")
        encoded = self.source_digest()
        require(encoded != self.original, "Replacement was not published")
        previous = self.monitor
        first_mount = mount()
        self.compose("up", "-d", "--no-deps", "--no-build", "--force-recreate", "monitor")
        self.attach_monitor()
        self.ready()
        require(previous != self.monitor and self.api("system")["paused"], "Recreation lost pause")
        require(encoded == self.source_digest(), "Startup modified replacement")
        print(f"PASS recreated monitor, changed mount ID={first_mount != mount()}", flush=True)
        current = details()
        retained = next(item for item in current["results"] if item["canRollback"])
        self.api("publications/" + retained["id"] + "/rollback", "POST",
                 {"fileId": file_id}, current["file"]["revision"])
        require(self.source_digest() == self.original, "Restored bytes differ from original")
        require(details()["file"]["status"] == "stopped", "Restored source automatically queued")
        require(int(self.api("system")["retainedBytes"]) == int(adjacent["outputBytes"]), "Lost displaced encode")
        print("PASS full original restored after container recreation, displaced encode retained", flush=True)

    def run_cycle(self, cycle):
        check_space()
        if cycle % 7 == 0:
            docker("restart", "--time", "35", self.monitor)
            self.ready()
            require(self.api("system")["paused"], "Lost durable pause")
            self.restarts += 1
        ids = [self.api("scans", "POST", {})["jobIds"] for _ in range(3)]
        require(ids[0] == ids[1] == ids[2], "Duplicate pending scans")
        if cycle > 1:
            page = self.api("files")
            require(page["total"] == 1, "Generated output reentered catalog")
            item = page["items"][0]
            self.api(f"files/{item['id']}/requeue", "POST", {}, item["revision"])
        if cycle % 5 == 0:
            self.outage()
        self.api("processing", "PUT", {"paused": False})
        wait_for(lambda: self.api("system")["activeJobs"] == 0, "jobs stuck")
        self.api("processing", "PUT", {"paused": True})
        report = self.api("system")
        require(report["counts"].get("transcoded") == 1 and report["counts"]["total"] == 1, "Unexpected file state")
        results = self.api("results?limit=1")
        require(results["total"] == cycle, "Missing or duplicate result")
        path = results["items"][0]["path"]
        require(path.startswith("fixture.") and "/" not in path, "Unexpected output path")
        streams = json.loads(docker("exec", self.monitor, "ffprobe", "-v", "error", "-count_frames",
                                    "-show_entries", "stream=codec_name,nb_read_frames", "-of", "json",
                                    "/data/" + path))["streams"]
        require(len(streams) == 1 and streams[0]["codec_name"] == "hevc" and
                streams[0]["nb_read_frames"] == "75", "Output coverage mismatch")
        require(self.source_digest() == self.original, "Original changed")
        require(self.api("jobs?status=failed")["total"] == 0, "Unexpected failure")
        require(self.api("jobs?status=running")["total"] == 0, "Leaked job ownership")
        recent = self.api("jobs?status=succeeded&limit=3")["items"]
        encoded = [item for item in recent if item["kind"] == "transcode"]
        require(len(encoded) == 1 and encoded[0]["stage"] == "", "Missing settled encode")
        job_id = encoded[0]["id"]
        attempts = self.api(f"jobs/{job_id}/attempts?limit=1")
        require(attempts["total"] == 1 and attempts["items"][0]["outcome"] == "succeeded",
                "Unexpected attempt history")
        print(f"PASS cycle={cycle} seconds={int(time.monotonic() - self.started)} "
              f"restarts={self.restarts} holds={self.holds} outputs={results['total']} "
              f"freeMiB={shutil.disk_usage('/').free // 1024**2} {self.sample()}", flush=True)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--minutes", type=int, default=0, choices=range(0, 241), metavar="0..240")
    parser.add_argument("--interval", type=int, default=90)
    parser.add_argument("--recovery", action="store_true", help="replace and restore across a container recreation")
    args = parser.parse_args()
    require(args.interval >= 10, "Use at least 10 seconds between cycles")
    signal.signal(signal.SIGTERM, lambda *_: exit(1))
    lab = Lab(args.recovery)
    try:
        lab.setup()
        if args.recovery:
            lab.test_recreation()
            return
        cycle = 0
        deadline = lab.started + args.minutes * 60
        while True:
            cycle += 1
            lab.run_cycle(cycle)
            target = lab.started + args.interval * cycle
            if target >= deadline:
                break
            time.sleep(max(0, target - time.monotonic()))
        print(f"SUMMARY cycles={cycle} outputs={cycle} holds={lab.holds} restarts={lab.restarts} "
              f"maxRssMiB={max(rss for rss, _ in lab.samples)/1024:.1f} "
              f"maxFds={max(fds for _, fds in lab.samples)}", flush=True)
    finally:
        lab.compose("down", "--volumes", "--timeout", "35")
    print("PASS lab cleaned up", flush=True)


if __name__ == "__main__":
    main()
