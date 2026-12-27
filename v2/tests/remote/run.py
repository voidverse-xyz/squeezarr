"""Run the v2 image in a temporary, private Docker network with synthetic media."""

import argparse
from contextlib import ExitStack
import json
import os
import secrets
import shutil
import subprocess
import time

IMAGE = "squeezarr-v2:lab"
LABEL = "org.squeezarr.test.remote"
USER = "1000:1000"
LIMITS = [
    "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges",
    "--user", USER, "--cpus=1.5", "--memory=1g", "--pids-limit=256",
    "--tmpfs", "/tmp:rw,nosuid,nodev,size=96m,mode=1777",
]


def require(condition, reason):
    if not condition:
        raise RuntimeError(reason)


def docker(*args, env=None, body=None, timeout=45):
    """Pass generated secrets through the environment, never in argv or output."""
    result = subprocess.run(
        ["docker", *args], env={**os.environ, **(env or {})},
        input=body, text=True, capture_output=True, timeout=timeout,
    )
    if result.returncode:
        # Avoid dumping Docker diagnostics, commands or container configuration.
        raise RuntimeError(f"Docker {args[0]} failed (exit {result.returncode})")
    return result.stdout.strip()


def wait_for(description, operation, timeout=90):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        check_space()
        value = operation()
        if value:
            return value
        time.sleep(0.4)
    raise RuntimeError(f"Timed out waiting for {description}")


def check_space():
    require(shutil.disk_usage("/").free >= 1280 * 1024**2, "Limited disk space, stopping test")


def inspect(kind, name):
    # Inspect only lab-owned objects. Never send the inspect response to stdout.
    return json.loads(docker(kind, "inspect", name))[0]


def mount(name, target, readonly=False):
    mode = ",readonly" if readonly else ""
    return ["--mount", f"type=volume,src={name},dst={target}{mode}"]


def environment(values):
    return [argument for name in values for argument in ("--env", name)]


def generate(image, media, marker):
    env = {"SQUEEZARR_ROOT_MARKER": marker} if marker else {}
    if not marker:
        docker("run", "--rm", "--pull=never", "--network=none", *LIMITS,
               *mount(media, "/data"), image, "enroll", "/data")
    fixture = """
        test "$(id -u):$(id -g)" = 1000:1000
        if test -n "${SQUEEZARR_ROOT_MARKER:-}"; then
            printf '%s\\n' "$SQUEEZARR_ROOT_MARKER" > /data/.squeezarr-root
        fi
        ffmpeg -nostdin -loglevel error -f lavfi -i testsrc2=size=640x360:rate=24,setparams=color_trc=bt709:color_primaries=bt709:colorspace=bt709 \
          -frames:v 480 -an -c:v libx264 -threads 2 -crf 4 -preset ultrafast \
          -pix_fmt yuv420p -color_trc bt709 -colorspace bt709 -color_primaries bt709 \
          /data/fixture.mkv
        sha256sum /data/fixture.mkv
    """
    output = docker(
        "run", "--rm", "--pull=never", "--network=none", *LIMITS,
        *mount(media, "/data"), *environment(env),
        "--entrypoint", "/bin/sh", image, "-ec", fixture, env=env,
    )
    return output.split()[0]


class Lab:
    def __init__(self, cleanup, home=False):
        self.cleanup = cleanup
        self.home = home
        self.retained = None
        self.name = "squeezarr-remote-" + secrets.token_hex(8)
        self.label = f"{LABEL}={self.name}"
        self.image = inspect("image", IMAGE)["Id"]
        self.token = secrets.token_urlsafe(32)
        self.marker = secrets.token_urlsafe(32)
        self.network = docker("network", "create", "--internal", "--label", self.label, self.name)
        self.track("network", self.network)
        require(inspect("network", self.network)["Internal"], "Network must be isolated")
        self.media = self.volume("media")
        self.config = self.volume("config")
        self.spools = {role: self.volume(role) for role in ("worker1", "worker2")}
        self.original = generate(self.image, self.media, None if home else self.marker)
        # Populate fresh named volumes at the non-root mount points owned by
        # the image before attaching them read-only below /spools.
        for spool in self.spools.values():
            docker(
                "run", "--rm", "--pull=never", "--network=none", *LIMITS,
                *mount(spool, "/spool"), "--entrypoint", "/bin/sh",
                self.image, "-ec", "test -w /spool",
            )

    def track(self, kind, name):
        def release():
            obj = inspect(kind, name)
            labels = (obj["Config"] if kind == "container" else obj)["Labels"]
            require(labels.get(LABEL) == self.name, "Refusing to release an unowned resource")
            if kind == "container":
                docker("container", "rm", "--force", name)
            else:
                docker(kind, "rm", name)

        self.cleanup.callback(release)

    def volume(self, suffix):
        name = docker("volume", "create", "--label", self.label, self.name + "-" + suffix)
        self.track("volume", name)
        obj = inspect("volume", name)
        require(
            obj["Labels"].get(LABEL) == self.name and obj["Driver"] == "local" and not obj["Options"],
            "Expected a fresh local volume",
        )
        return name

    def create(self, role, *, invalid=False):
        check_space()
        env = {
            "SQUEEZARR_ROOT_MARKER": self.marker,
            "SQUEEZARR_INSECURE_WORKERS": "true",
            "SQUEEZARR_RUNNER_TOKEN": secrets.token_urlsafe(32) if invalid else self.token,
        }
        if role == "monitor":
            env.update({
                "SQUEEZARR_PASSWORDLESS": "true",
                "SQUEEZARR_PUBLICATION": "adjacent",
                "SQUEEZARR_LOCAL_SLOTS": "0",
                "DATA_DIR": "/data",
                "CONFIG_DIR": "/config",
            })
            mounts = {"/data": (self.media, True), "/config": (self.config, True)}
            for worker, spool in self.spools.items():
                mounts["/spools/" + worker] = (spool, False)
        else:
            env.update({
                "SQUEEZARR_RUNNER_URL": "ws://monitor:3000/ws/runner/v2",
                "SQUEEZARR_WORKER_ID": role,
                "DATA_DIR": "/input",
            })
            mounts = {"/input": (self.media, False), "/spool": (self.spools[role], True)}

        options = []
        if self.home:
            # Only media is shared. A remote render must fit without monitor scratch.
            del env["SQUEEZARR_INSECURE_WORKERS"], env["SQUEEZARR_ROOT_MARKER"]
            if role == "monitor":
                env["SQUEEZARR_HOME_LAN"] = "true"
                mounts = {"/data": (self.media, True), "/config": (self.config, True)}
                options.extend(["--tmpfs", "/scratch:rw,nosuid,nodev,size=1m,uid=1000,gid=1000,mode=0700"])
            else:
                env = {
                    "HOST_IP": "monitor", "MONITOR_PORT": "3000", "NODE_NAME": role,
                    "SQUEEZARR_RUNNER_TOKEN": env["SQUEEZARR_RUNNER_TOKEN"],
                }
                mounts = {"/data": (self.media, True), "/spool": (self.spools[role], True)}
        for target, (volume, writable) in mounts.items():
            options.extend(mount(volume, target, not writable))
        alias = "denied" if invalid else role
        container = docker(
            "create", "--pull=never", "--name", self.name + "-" + alias,
            "--label", self.label, "--network", self.name, "--network-alias", alias,
            *LIMITS, *options, *environment(env), self.image, env=env,
        )
        self.track("container", container)
        spec = inspect("container", container)
        require(spec["Config"]["User"] == USER, "Unexpected process user")
        require(not spec["HostConfig"]["PortBindings"], "Published ports are forbidden")
        require(spec["HostConfig"]["NetworkMode"] == self.name, "Unexpected network")
        require(spec["Config"]["Labels"].get(LABEL) == self.name, "Missing test label")
        actual = {
            row["Destination"]: (row.get("Name"), row["RW"])
            for row in spec["Mounts"] if row["Type"] != "tmpfs"
        }
        require(actual == mounts, "Unexpected bind, permission, or volume")
        docker("start", container)
        if role == "monitor":
            self.monitor = container
        return container

    def shell(self, script):
        return docker("exec", self.monitor, "/bin/sh", "-ec", script)

    def api(self, route, method="GET", payload=None, *, revision=None):
        # HTTP/1.0 avoids chunk framing. Dial the API over loopback inside the
        # monitor so even its passwordless dashboard is unreachable from outside.
        body = json.dumps(payload, ensure_ascii=True) if payload is not None else ""
        match = f'If-Match: "{revision}"\r\n' if revision is not None else ""
        request = (
            f"{method} /api/v2/{route} HTTP/1.0\r\nHost: monitor\r\n"
            f"Idempotency-Key: {secrets.token_hex(16)}\r\n{match}"
            f"Content-Type: application/json\r\nContent-Length: {len(body)}\r\n\r\n{body}"
        )
        data = docker(
            "exec", "-i", self.monitor, "/bin/bash", "-ec",
            "exec 3<>/dev/tcp/127.0.0.1/3000; cat >&3; cat <&3", body=request, timeout=10,
        )
        _, _, content = data.partition("\n\n")
        result = json.loads(content)
        require(result.get("success"), f"{method} {route} rejected")
        return result["data"]

    def ready(self):
        try:
            return self.api("system")
        except RuntimeError:
            return None

    def workers(self):
        return {w["id"]: w for w in self.api("workers")}

    def encode_job(self):
        for job in self.api("jobs")["items"]:
            if job["kind"] == "transcode" and job["status"] != "superseded":
                return job
        return {}

    def pause(self, role, paused):
        url = "processing" if role == "all" else f"workers/{role}/pause"
        self.api(url, "PUT", {"paused": paused})

    def check_hardware_policy(self):
        for worker_id in ("worker1", "worker2"):
            caps = self.workers()[worker_id]["capabilities"]
            require(caps["hardwareStatus"] == "device_access_blocked", "Missing hardware policy")
            require("libx265" in caps["encoders"], "Software fallback did not pass preflight")
            require(not any(name.endswith(("_qsv", "_nvenc", "_vaapi")) for name in caps["encoders"]),
                    "Worker advertised an unverified hardware encoder")

        settings = self.api("settings")
        settings.pop("templates")
        profiles = settings["transcodeSettings"]
        for profile in profiles:
            profile["enabled"] = False
        primary = {
            **profiles[0], "id": "lab-qsv", "name": "Lab QSV", "isDefault": False, "enabled": True,
            "flags": "-map 0 -c copy -c:v hevc_qsv -b:v 8M -pix_fmt p010le",
        }
        if self.home:
            primary.update(id="lab-universal", name="Lab HEVC", flags="",
                           acceleration={"mode": "hardware", "codec": "hevc", "bitDepth": 10})
        profiles.append(primary)
        saved = self.api("settings", "PUT", settings, revision=settings["revision"])

        self.pause("all", False)
        wait_for("hardware-only plan", self.encode_job)
        # Ensure the scheduler can dispatch and complete independent work
        # while the definitely unsupported plan remains unassigned.
        scan_id = self.api("scans", "POST", {})["jobIds"][0]
        wait_for("independent scan", lambda: any(
            j["id"] == scan_id and j["status"] == "succeeded" for j in self.api("jobs")["items"]
        ))
        self.pause("all", True)
        job = self.encode_job()
        require(job["profileId"] == primary["id"] and job["attempts"] == 0 and not job["workerId"],
                "Hardware-only job acquired a lease")
        self.pristine()
        self.shell("test ! -e /data/fixture.hevc.mkv")
        print("The hardware-only job received zero leases. Enabling the explicit software fallback.", flush=True)

        settings["revision"] = saved["revision"]
        if self.home:
            primary["acceleration"].update(mode="preferred", quality={"x265Crf": 21})
            primary["verification"] = {"minSSIM": 0.94, "minSampleSSIM": 0.88}
        else:
            primary["fallbackFlags"] = "-map 0 -c copy -c:v libx265 -crf 22 -preset slow -pix_fmt yuv420p10le -threads 2"
        self.api("settings", "PUT", settings, revision=settings["revision"])

    def pristine(self):
        digest = self.shell("sha256sum /data/fixture.mkv").split()[0]
        require(digest == self.original, "Source media changed")
        if self.home:
            require(not self.shell("find /scratch /spools -type f -print"), "Unexpected monitor scratch files")
            return
        objects = self.shell("find /spools -type f -print")
        expected = f"/spools/worker1/{self.retained}" if self.retained else ""
        require(objects == expected, "Unexpected remaining or missing scratch objects")
        if self.retained:
            require(self.shell(f"cat {expected}") == "unowned", "Unclaimed object changed")

    def leave_unowned_file(self):
        # The dedicated worker is stopped. Place one unsigned file beside
        # its abandoned partial to prove enrollment cleanup checks ownership.
        self.retained = "scratch-" + secrets.token_hex(16)
        docker(
            "run", "--rm", "--pull=never", "--network=none", *LIMITS,
            *mount(self.spools["worker1"], "/spool"), "--entrypoint", "/bin/sh",
            self.image, "-ec", f"set -C; printf unowned > /spool/{self.retained}",
        )

    def check(self, crash, fallback):
        self.create("monitor")
        system = wait_for("paused monitor", self.ready)
        require(system["paused"], "A new installation must start paused")
        self.shell("test ! -w /spools/worker1 && test ! -w /spools/worker2")
        denied = self.create("worker2", invalid=True)
        worker1 = self.create("worker1")
        wait_for("authentication rejection", lambda: inspect("container", denied)["State"]["Status"] == "exited")
        require(inspect("container", denied)["State"]["ExitCode"] != 0, "Bad token was accepted")
        require("worker2" not in self.workers(), "Unauthenticated worker visible")
        worker2 = self.create("worker2")
        wait_for("both workers", lambda: {"worker1", "worker2"} <= self.workers().keys())
        worker = self.workers()["worker1"]
        require(worker["platform"] == "linux" and worker["cores"] >= 1, "Missing worker metrics")
        require(worker["connectedAt"] > 0 and worker["uptimeSeconds"] >= 0, "Invalid worker timestamps")
        require(not worker["gpuAvailable"] and worker["gpuPercent"] is None, "Unverified GPU advertised")
        if crash:
            require(worker["scratchRecovery"], "Crash test requires user xattrs and stable file birth times")
        for container in (worker1, worker2):
            if self.home:
                docker("exec", container, "/bin/sh", "-ec",
                       "test -r /data/fixture.mkv && test -w /data && test -w /spool && test ! -e /config/squeezarr.db")
                continue
            docker(
                "exec", container, "/bin/sh", "-ec",
                "test ! -w /input && test -r /input/fixture.mkv && test -w /spool && test ! -e /config/squeezarr.db",
            )
        self.pristine()
        if self.home:
            print("Legacy connection settings accepted. Invalid token rejected. Shared media, private worker spools and a 1 MiB monitor scratch limit.", flush=True)
        else:
            print("Rejected the invalid token. Both enrolled workers see read-only media.", flush=True)

        self.pause("worker2", True)
        if fallback:
            self.check_hardware_policy()
        self.pause("all", False)

        def encoding():
            job = self.encode_job()
            return job.get("status") == "running" and job.get("workerId") == "worker1" and job.get("progress")

        wait_for("worker1 encoding frames", encoding)
        self.pause("all", True)
        if crash:
            docker("kill", "--signal", "KILL", worker1)
        else:
            docker("stop", "--time", "20", worker1)
        wait_for("lease loss", lambda: self.encode_job().get("status") == "waiting")
        self.shell("test ! -e /data/fixture.hevc.mkv")
        if crash:
            if self.home:
                partial = docker("run", "--rm", "--pull=never", "--network=none", *LIMITS,
                                 *mount(self.spools["worker1"], "/spool", True), "--entrypoint", "find",
                                 self.image, "/spool", "-type", "f", "-name", "scratch-*", "-print").splitlines()
            else:
                partial = self.shell("find /spools/worker1 -type f -name 'scratch-*' -print").splitlines()
            require(len(partial) == 1, "SIGKILL did not leave exactly one abandoned encode")
            self.leave_unowned_file()
        else:
            self.pristine()
            print("A worker disconnect revoked the live lease and retired its scratch file.", flush=True)

        docker("start", worker1)
        wait_for("worker1 reconnect", lambda: "worker1" in self.workers())
        recovered = self.workers()["worker1"]
        require(recovered["connectedAt"] > worker["connectedAt"], "Stale worker session")
        if crash:
            require(recovered["recoveredScratch"] == 1, "Abandoned encode not recovered")
            require(recovered["unresolvedScratch"] == 1, "Unknown object not reported")
            self.pristine()
            print("After SIGKILL, fresh enrollment removed the owned partial and kept the unclaimed file.", flush=True)
        self.pause("worker1", True)
        self.pause("worker2", False)
        self.pause("all", False)

        def finished():
            job = self.encode_job()
            if job.get("status") in {"failed", "held", "rejected"}:
                raise RuntimeError(f"Unexpected result {job['status']} ({job['reason']})")
            return job if job.get("status") == "succeeded" else None

        job = wait_for("worker2 verified publication", finished, timeout=360)
        require(job["workerId"] == "worker2" and job["attempts"] == 2, "Unexpected lease history")
        self.pristine()
        if self.home:
            for container in (worker1, worker2):
                digest = docker("exec", container, "sha256sum", "/data/fixture.mkv").split()[0]
                require(digest == self.original, "Worker source changed")
                docker("exec", container, "test", "-s", "/data/fixture.hevc.mkv")
                require(not docker("exec", container, "find", "/data", "-name", ".squeezarr-*.stage"), "Unsettled render stage")
                objects = docker("exec", container, "find", "/spool", "-type", "f", "-print")
                expected = f"/spool/{self.retained}" if self.retained and container == worker1 else ""
                require(objects == expected, "Worker scratch cleanup mismatch")
                if expected:
                    require(docker("exec", container, "cat", expected) == "unowned", "Unclaimed object changed")
        output = self.shell(
            "ffprobe -v error -count_frames -select_streams v:0 "
            "-show_entries stream=codec_name,nb_read_frames,pix_fmt -of json /data/fixture.hevc.mkv"
        )
        track = json.loads(output)["streams"][0]
        require(track["codec_name"] == "hevc" and int(track["nb_read_frames"]) == 480, "Incomplete output")
        if fallback:
            require(track["pix_fmt"] == "yuv420p10le", "Fallback lost 10-bit output")
            file_id = self.api("files")["items"][0]["id"]
            attempts = self.api(f"files/{file_id}")["attempts"]
            transcodes = [a for a in attempts if a["jobId"] == job["id"]]
            require(len(transcodes) == 2 and all(a["fallback"] and a["encoder"] == "libx265" and
                    a["backend"] == "cpu" and not a.get("gpuId") for a in transcodes),
                    "Missing fallback evidence for an attempt")
            if self.home:
                require(all(a["qualityControl"] == "crf" and a["qualityValue"] == 21 for a in transcodes),
                        "Selected CRF missing from history")
                verified = next(a["verification"] for a in transcodes if a["outcome"] == "succeeded")
                require(verified["meanSSIM"] >= 0.94 and verified["worstSSIM"] >= 0.88 and
                        len(verified["samples"]) >= 10, "Incomplete monitor quality evidence")
                print("Verified reference quality across the entire Home LAN encode.", flush=True)
            print("Both attempts recorded fallback and the verified output is 10-bit HEVC.", flush=True)
        self.api("scans", "POST", {})
        wait_for("follow-up scan", lambda: self.api("system")["activeJobs"] == 0)
        require(self.api("files")["total"] == 1, "An output was rediscovered as a source")
        self.pause("all", True)
        print("Worker2 completed the retry. Verified 480 HEVC frames, source hash and scan exclusion.", flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--crash", action="store_true", help="kill the worker during encoding and verify recovery")
    parser.add_argument("--fallback", action="store_true", help="test hardware admission and opt-in software fallback")
    parser.add_argument("--home", action="store_true", help="test home LAN delivery directly beside the source")
    parser.add_argument("--image", default=IMAGE, help="local image tag to test, never pulled")
    args = parser.parse_args()
    IMAGE = args.image
    check_space()
    with ExitStack() as cleanup:
        Lab(cleanup, args.home).check(args.crash, args.fallback)
    print("Removed all lab containers, named volumes and the isolated network.")
