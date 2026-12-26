"""Rehearse v1 export, review, offline activation and restart on synthetic volumes."""

import argparse
import json
import os
from pathlib import Path
import secrets
import subprocess
from contextlib import ExitStack


BASE = Path(__file__).resolve().parents[2]
LABEL = "org.squeezarr.test.migration"
SEED = """
import * as db from "./backend/database/index.js";
import * as mongo from "./backend/services/mongo.js";
await mongo.start();
try {
    await db.connect();
    await db.getModel("settings").create({
        settingsId:"main", processingPaused:false, autoScanIntervalMinutes:47,
        builtinOverrides:[{id:"default-hevc", enabled:false}],
    });
    await db.getModel("files").create({
        fileId:"staged", status:"queued", path:"/data/movies/sample.mkv", size:1234
    });
    await db.getModel("files").create({
        fileId:"old", status:"failed", path:"/data/tv/episode.mkv", size:4500
    });
    await db.getModel("jobs").create({
        jobId:"pending", type:"TRANSCODE_FILE", payload:{fileId:"staged",settingId:"default-hevc"},
        status:"pending", createdAt:125
    });
    await db.getModel("jobs").create({
        jobId:"failed", type:"PROBE_FILE", payload:{fileId:"old"},
        status:"failed", createdAt:10, startedAt:11, finishedAt:120
    });
} finally {
    await db.close();
    await mongo.stop();
}
"""

CHECK = r"""
set -eu
/app/squeezarr >/tmp/test.log 2>&1 &
server=$!
trap 'kill -TERM "$server" 2>/dev/null || true; wait "$server"' EXIT
for i in $(seq 1 35); do
    /app/squeezarr health && break
    sleep 1
done
for route in system settings jobs files; do
    exec 3<>/dev/tcp/127.0.0.1/3000
    printf 'GET /api/v2/%s HTTP/1.0\r\nHost: localhost\r\n\r\n' "$route" >&3
    cat <&3 | sed '1,/^\r$/d'
    echo
    exec 3>&-
done
"""


def docker(*args, body=None, env=None, fail=False):
    proc = subprocess.run(["docker", *args], capture_output=True, text=True,
                          input=body, timeout=100, env={**os.environ, **(env or {})})
    if (proc.returncode == 0) == fail:
        raise RuntimeError(f"Unexpected docker {args[0]} result ({proc.returncode})")
    return proc.stdout.strip()


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def mount(name, path, readonly=False):
    return ["--mount", f"type=volume,src={name},dst={path}" + (",readonly" if readonly else "")]


def test(v1, v2, stack):
    images = [docker("image", "inspect", "--format", "{{.Id}}", ref) for ref in (v1, v2)]
    old, new = images
    namespace = "squeezarr-migration-" + secrets.token_hex(8)

    def release(name):
        obj = json.loads(docker("volume", "inspect", name))[0]
        require(obj["Labels"].get(LABEL) == namespace, "Wrong volume owner")
        docker("volume", "rm", name)

    def volume(kind):
        name = docker("volume", "create", "--label", f"{LABEL}={namespace}", namespace + "-" + kind)
        stack.callback(release, name)
        obj = json.loads(docker("volume", "inspect", name))[0]
        require(obj["Labels"].get(LABEL) == namespace and not obj["Options"] and obj["Driver"] == "local",
                "Expected fresh local volume")
        return name

    snapshot, export, media, catalog = [volume(kind) for kind in ("snapshot", "export", "media", "catalog")]
    limits = ["--network=none", "--read-only", "--pull=never", "--cap-drop=ALL", "--user", "1000:1000",
              "--security-opt=no-new-privileges", "--memory=1100m", "--cpus=1.5", "--pids-limit=240"]
    node = ["run", "-i", "--rm", *limits, "--tmpfs", "/tmp:size=640m,mode=1777", "--tmpfs", "/data",
            "--no-healthcheck", "-w", "/server", "--entrypoint", "node"]
    app = ["run", "--rm", *limits, "--tmpfs", "/tmp:size=96m,mode=1777"]

    docker(*node, *mount(snapshot, "/config"), old, "--input-type=module", "-", body=SEED)
    print("Stopped v1 with a synthetic MongoDB catalog.", flush=True)
    output = docker(*node, *mount(snapshot, "/snapshot", True), *mount(export, "/config"),
                    old, "--input-type=module", "-", body=(BASE / "tools/export-v1.mjs").read_text())
    require(json.loads(output) == {"settings": 1, "files": 2, "jobs": 2}, "Export count mismatch")
    print("Read-only snapshot exported through the matching v1 runtime.", flush=True)

    docker(*app, *mount(media, "/data"), "--entrypoint", "mkdir", new, "/data/movies", "/data/tv")
    docker(*app, *mount(media, "/data"), new, "enroll", "/data/movies", "/data/tv")
    docker(*app, *mount(media, "/data", True), *mount(export, "/config"), "--entrypoint", "sh", new, "-ec",
           "umask 077; /app/squeezarr mappings > /config/roots.json")

    def migration(*args, fail=False):
        return docker(*app, *mount(export, "/input", True), *mount(catalog, "/config"),
                      "--entrypoint", "/app/squeezarr-import", new, "-source", "/input/export",
                      "-roots", "/input/roots.json", *args, fail=fail)

    dry = json.loads(migration())
    require(dry["verified"], "Dry run rejected synthetic records")
    expected = dry["manifestSha256"]
    target = ["-target", "/config/catalog", "-manifest"]
    applied = json.loads(migration("-apply", *target, expected))
    require(applied["verified"] and applied["manifestSha256"] == expected, "Manifest mismatch")
    print("Dry run and paused review copy agree.", flush=True)

    def check(review):
        env = {"SQUEEZARR_HOME_LAN": "true", "SQUEEZARR_RUNNER_TOKEN": secrets.token_urlsafe(32),
               "SQUEEZARR_PASSWORDLESS": "true", "CONFIG_DIR": "/config/catalog"}
        args = [item for key in env for item in ("-e", key)]
        output = docker(*app, *mount(media, "/data", True), *mount(catalog, "/config"), *args,
                        "--entrypoint", "bash", new, "-ec", CHECK, env=env)
        rows = [json.loads(line)["data"] for line in output.splitlines() if line.strip()]
        status, settings, jobs, files = rows
        require(status["paused"] and status["reviewOnly"] == review and status["publication"] == "disabled",
                "Unexpected startup authority")
        require(settings["autoScanIntervalMinutes"] == 47, "Settings lost")
        require(files["total"] == 2 and jobs["total"] >= 2, "History lost")
        if not review:
            require(status["counts"].get("stopped") == 1 and status["counts"].get("failed") == 1,
                    "Legacy jobs became eligible")
            require(not any(job["status"] == "running" for job in jobs["items"]), "Unexpected dispatch")

    check(True)
    migration("-activate", *target, "0" * 64, fail=True)
    check(True)
    activated = json.loads(migration("-activate", *target, expected))
    require(activated["verified"] and activated["mode"] == "activate", "Offline activation failed")
    check(False)
    check(False)
    migration("-activate", *target, expected, fail=True)
    print("Incorrect and repeated activation rejected. Paused catalog, settings and history survived restart.")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--v1", required=True, help="local v1 image tag")
    parser.add_argument("--v2", required=True, help="local candidate image tag")
    args = parser.parse_args()
    with ExitStack() as cleanup:
        test(args.v1, args.v2, cleanup)
    print("Migration fixtures removed.")
