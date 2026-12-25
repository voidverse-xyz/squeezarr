"""A real backlog across scratch exhaustion, a read-only remount and recovery."""

import signal
import time

from run import Lab, check_space, docker, require, wait_for


COUNT = 130


class BurstLab(Lab):
    def __init__(self):
        super().__init__()
        self.overrides = ["compose.readonly.yaml", "compose.limited.yaml"]

    def assert_access(self, writable):
        spec = self.attach_monitor()
        mount = next(m for m in spec["Mounts"] if m["Destination"] == "/data")
        require(mount["RW"] == writable, "Incorrect media access")

    def reconfigure(self, writable):
        self.overrides = [] if writable else ["compose.readonly.yaml"]
        self.validate()
        self.compose("up", "-d", "--no-build", "--no-deps", "--force-recreate", "monitor")
        self.assert_access(writable)
        wait_for(lambda: docker("inspect", "-f", "{{.State.Health.Status}}", self.monitor) == "healthy",
                 "monitor restart")
        require(self.api("system")["paused"], "Recreation lost the pause")

    def check_inputs(self):
        hashes = docker("exec", self.monitor, "sh", "-ec",
                        "sha256sum /data/fixture.mkv /data/copy-*.mkv | grep -v '[.]hevc[.]'")
        values = [row.split()[0] for row in hashes.splitlines()]
        require(len(values) == COUNT and all(value == self.original for value in values), "Original changed")
        require(self.api("jobs?status=failed")["total"] == 0, "Infrastructure caused terminal job failures")
        status = self.api("system")
        require(status["counts"]["total"] == COUNT and not status["counts"].get("failed"), "Unexpected files")

    def check_blocked(self):
        root = self.api("system")["roots"][0]
        require(root["status"] == "held" and root["reason"] == "read_only_storage", "Missing write hold")
        jobs = self.api("jobs?status=waiting&limit=200")
        waiting = [item for item in jobs["items"] if item["kind"] == "transcode"]
        require(len(waiting) == 1 and waiting[0]["attempts"] == 1, "Repeated read-only attempt")
        pending = self.api("jobs?status=pending&limit=200")
        untouched = [item for item in pending["items"] if item["kind"] == "transcode" and item["attempts"] == 0]
        require(len(untouched) == COUNT - 1, "Backlog escaped hold")
        require(self.api("results")["total"] == 0, "Write on a blocked destination")
        self.check_inputs()

    def run(self):
        self.setup()
        self.assert_access(False)
        require(int(self.api("system")["workers"][0]["availableBytes"]) < 64 * 1024**2, "Spacious scratch")
        # Only the fixture service has write access to this fresh test volume.
        self.compose("run", "--rm", "--no-deps", "--entrypoint", "/bin/sh", "fixture", "-ec",
                     'for i in $(seq 1 129); do cp /data/fixture.mkv "/data/copy-$i.mkv"; done')
        self.api("processing", "PUT", {"paused": False})
        wait_for(lambda: self.api("system")["counts"].get("queued") == COUNT, "all inputs probed", timeout=180)
        time.sleep(3)
        self.api("processing", "PUT", {"paused": True})
        pending = self.api("jobs?status=pending&limit=200")
        require(pending["total"] == COUNT and all(not item["attempts"] for item in pending["items"]),
                "Offered work despite insufficient scratch")
        self.check_inputs()
        print("PASS 130 real probes, no encode attempts below the scratch reserve", flush=True)

        self.reconfigure(False)
        self.api("processing", "PUT", {"paused": False})
        wait_for(lambda: self.api("system")["roots"][0]["status"] == "held", "read-only hold")
        self.check_blocked()
        # Observe two automatic marker checks, including the second-pass delay.
        time.sleep(33)
        self.check_blocked()
        self.api("processing", "PUT", {"paused": True})
        print("PASS read-only publication held after one attempt, 129 untouched and zero failures", flush=True)

        self.reconfigure(True)
        self.api("processing", "PUT", {"paused": False})
        deadline = time.monotonic() + 900
        checkpoint = 0
        while time.monotonic() < deadline:
            check_space()
            status = self.api("system")
            require(not status["counts"].get("failed"), "A source failed during recovery")
            complete = status["counts"].get("transcoded", 0)
            if complete >= checkpoint + 25:
                checkpoint = complete
                print(f"Recovered {complete}/{COUNT} files", flush=True)
            if status["activeJobs"] == 0:
                break
            time.sleep(3)
        else:
            raise TimeoutError("Backlog did not drain")
        self.api("scans", "POST", {})
        wait_for(lambda: self.api("system")["activeJobs"] == 0, "final scan")
        self.api("processing", "PUT", {"paused": True})
        self.check_inputs()
        outputs = self.api("results?limit=200")
        require(outputs["total"] == COUNT and len({r["path"] for r in outputs["items"]}) == COUNT,
                "Duplicate or missing output")
        require(all(r["status"] == "transcoded" for r in outputs["items"]), "Unexpected result")
        require(self.api("system")["counts"].get("transcoded") == COUNT, "Recovery incomplete")
        print("PASS 130 verified adjacent results, unchanged originals, zero failed jobs, clean rescan", flush=True)


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, lambda *_: exit(1))
    lab = BurstLab()
    try:
        lab.run()
    finally:
        lab.compose("down", "--volumes", "--timeout", "35")
