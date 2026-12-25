// Own the smoke fixtures end to end. A fresh networkless container cannot
// accidentally issue browser commands to an existing monitor.
import { execFileSync, spawn } from "node:child_process";
import { randomUUID } from "node:crypto";
import { once } from "node:events";
import { copyFile, mkdir, mkdtemp, readdir, writeFile } from "node:fs/promises";
import { join, resolve } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { check } from "./fixture.mjs";

const root = "/tmp/media";
const build = resolve(process.env.SQUEEZARR_TEST_BUILD || "/app");
const worker = "v2-browser";

async function prepare() {
    check(process.env.SQUEEZARR_TEST_MEDIA === "1" && process.getuid() !== 0, "An unprivileged media lab is required.");
    check((await readdir("/sys/class/net")).join() === "lo", "Disable networking for the lab.");
    // Refuse a pre-existing mount or directory at the fixture path.
    await mkdir(root);
    const movies = join(root, "Movies");
    await mkdir(movies);
    await writeFile(join(root, ".squeezarr-root"), worker + "\n", { flag: "wx" });
    const example = join(movies, "Example.mkv");
    execFileSync("ffmpeg", [
        "-v",
        "error",
        "-nostdin",
        "-f",
        "lavfi",
        "-i",
        "testsrc2=size=240x160:rate=25:duration=1",
        "-an",
        "-c:v",
        "libx264",
        "-crf",
        "12",
        "-preset",
        "ultrafast",
        "-threads",
        "1",
        "-pix_fmt",
        "yuv420p",
        "-color_trc",
        "bt709",
        "-color_primaries",
        "bt709",
        "-colorspace",
        "bt709",
        example,
    ]);
    for (let i = 1; i <= 51; i++) await copyFile(example, join(movies, "Episode-" + i + ".mkv"));
}

async function dashboard(passwordless) {
    const dir = await mkdtemp("/tmp/squeezarr-smoke-");
    const scratch = join(dir, "scratch");
    await mkdir(scratch);
    const password = passwordless ? "" : randomUUID();
    const monitor = spawn(join(build, "squeezarr"), [], {
        stdio: "ignore",
        env: {
            PATH: "/usr/bin:/bin",
            PORT: "5000",
            DATA_DIR: root,
            CONFIG_DIR: join(dir, "config"),
            FRONTEND_DIR: join(build, "web"),
            NODE_NAME: worker,
            SQUEEZARR_ROOT_MARKER: worker,
            SQUEEZARR_RUNNER_TOKEN: randomUUID(),
            SQUEEZARR_SCRATCH_DIR: scratch,
            SQUEEZARR_PASSWORD: password,
            SQUEEZARR_PASSWORDLESS: String(passwordless),
        },
    });
    const exit = once(monitor, "exit");
    try {
        let ready = false;
        for (let tries = 0; tries < 120 && !ready; tries++) {
            check(monitor.exitCode === null && monitor.signalCode === null, "Fixture monitor stopped.");
            const res = await fetch("http://127.0.0.1:5000/api/v2/health", {
                redirect: "error",
                signal: AbortSignal.timeout(2000),
            }).catch(() => null);
            ready = !!res?.ok;
            await res?.body?.cancel();
            if (!ready) await delay(250);
        }
        check(ready, "Fixture monitor did not start.");
        const flag = passwordless ? "--passwordless" : "--password";
        console.log("Testing dashboard", flag);
        const test = spawn(process.execPath, ["smoke.mjs", flag, "--expect-files=52"], {
            stdio: "inherit",
            env: { ...process.env, SQUEEZARR_TEST_PASSWORD: password },
        });
        const [code] = await once(test, "exit");
        check(code === 0, "Dashboard regression.");
    } finally {
        monitor.kill("SIGTERM");
        const [status] = await exit;
        check(status === 0, "Monitor did not shut down cleanly.");
    }
}

await prepare();
await dashboard(false);
await dashboard(true);
await import("./publication.mjs");
