// This suite owns its monitor, catalog and synthetic files. It has no option
// to select an existing server or media path. Run in a networkless test image.
import { execFile, spawn } from "node:child_process";
import { randomUUID, createHash } from "node:crypto";
import { copyFile, mkdir, mkdtemp, readdir, readFile, writeFile } from "node:fs/promises";
import { join, resolve } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { promisify } from "node:util";
import { chromium } from "playwright";
import { CheckFailed, check } from "./fixture.mjs";
import { button, command, dialog, layout, processing } from "./interactions.mjs";

const run = promisify(execFile);
const baseURL = "http://127.0.0.1:5016";
const build = resolve(process.env.SQUEEZARR_TEST_BUILD || "/app");
const name = "Synthetic.mkv";
const other = "Separate.mkv";
let monitor;
let browser;
let stage = "isolation checks";

function digest(data) {
    return createHash("sha256").update(data).digest("hex");
}

async function get(path) {
    const result = await fetch(baseURL + "/api/v2/" + path, { redirect: "error", signal: AbortSignal.timeout(3000) });
    check(result.ok, "Monitor read failed.");
    return (await result.json()).data;
}

async function waitFor(condition) {
    for (let n = 0; n < 200; n++) {
        check(monitor.exitCode === null && monitor.signalCode === null, "Monitor stopped unexpectedly.");
        if (await condition()) return;
        await delay(250);
    }
    throw new CheckFailed("Monitor did not reach expected state.");
}

async function start() {
    check(process.env.SQUEEZARR_TEST_MEDIA === "1", "Requires the explicit test-media setting.");
    check(process.getuid() !== 0, "Requires a non-root test user.");
    check((await readdir("/sys/class/net")).join() === "lo", "Requires a networkless container.");
    const directory = await mkdtemp("/tmp/squeezarr-ui-");
    const root = join(directory, "media");
    const scratch = join(directory, "scratch");
    await mkdir(root);
    await mkdir(scratch);
    const marker = randomUUID();
    await writeFile(join(root, ".squeezarr-root"), marker + "\n", { flag: "wx" });
    await run("ffmpeg", [
        "-v",
        "error",
        "-nostdin",
        "-f",
        "lavfi",
        "-i",
        "testsrc2=size=320x180:rate=24:duration=3",
        "-c:v",
        "libx264",
        "-crf",
        "2",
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
        join(root, name),
    ]);
    await copyFile(join(root, name), join(root, other));
    monitor = spawn(join(build, "squeezarr"), [], {
        stdio: "ignore",
        env: {
            PATH: "/usr/bin:/bin",
            PORT: "5016",
            NODE_NAME: marker,
            DATA_DIR: root,
            CONFIG_DIR: join(directory, "config"),
            FRONTEND_DIR: join(build, "web"),
            SQUEEZARR_SCRATCH_DIR: scratch,
            SQUEEZARR_ROOT_MARKER: marker,
            SQUEEZARR_PASSWORDLESS: "true",
            SQUEEZARR_RUNNER_TOKEN: randomUUID(),
            SQUEEZARR_PUBLICATION: "controlled",
            SQUEEZARR_RETENTION_DAYS: "2",
        },
    });
    await waitFor(async () => {
        const status = await get("system").catch(() => null);
        if (!status) return false;
        check(status.workers.length === 1 && status.workers[0].name === marker, "Unrecognized test monitor.");
        check(status.paused && status.publication === "controlled" && !status.reviewOnly, "Unexpected test policy.");
        return status.workers[0].status === "idle" && status.roots[0].status === "healthy";
    });
    return root;
}

async function runSuite(root) {
    const source = join(root, name);
    const original = digest(await readFile(source));
    browser = await chromium.launch({ args: ["--no-sandbox"] });
    const page = await browser.newPage({ baseURL, viewport: { width: 1024, height: 880 }, serviceWorkers: "block" });
    page.setDefaultTimeout(15000);
    let failures = 0;
    page.on("pageerror", (error) => {
        failures++;
        console.error("Page error during", stage, error.name);
    });
    page.on("response", (r) => {
        if (r.status() >= 400) {
            failures++;
            const resource = new URL(r.url()).pathname.split("/")[3];
            console.error("HTTP error during", stage, r.request().method(), resource, r.status());
        }
    });
    await page.route("**/*", (route) => {
        const request = route.request();
        const url = new URL(request.url());
        const allowed =
            request.method() === "GET" ||
            (request.method() === "PUT" && url.pathname === "/api/v2/processing") ||
            (request.method() === "POST" &&
                /^\/api\/v2\/(?:files\/[a-z0-9_-]+\/(?:deletion|delete)|results\/[a-z0-9_-]+\/replace|publications\/[a-z0-9_-]+\/rollback)$/i.test(
                    url.pathname,
                ));
        if (url.origin === baseURL && allowed) return route.continue();
        console.error("Unexpected request during", stage, request.method());
        failures++;
        return route.abort();
    });
    stage = "verified adjacent publication";
    await page.goto("/");
    await processing(page, false);
    await waitFor(async () => (await get("system")).activeJobs === 0);
    await processing(page, true);
    const files = (await get("files")).items;
    check(files.length === 2, "Unexpected file count.");
    const file = files.find((item) => item.path === name);
    check(file.path === name && file.status === "transcoded", "Missing adjacent output.");
    const details = () => get("files/" + file.id);
    const result = (await details()).results[0];
    check(
        result.canReplace && result.path.startsWith("Synthetic.") && !result.path.includes("/"),
        "Unsafe output path.",
    );
    const output = join(root, result.path);
    const encoded = digest(await readFile(output));
    check(encoded !== original && digest(await readFile(source)) === original, "Adjacent output changed the source.");
    async function expand(filename = name) {
        await page.goto("/dashboard?tab=files");
        await button(page, filename).click();
        await page.locator(".detail-body").waitFor();
    }
    await expand();

    stage = "manual replacement";
    await button(page, "Replace original").click();
    const replace = dialog(page, "Replace the original from this output?");
    await layout(page);
    await command(page, /^results\/[^/]+\/replace$/, () => button(replace, "Replace original").click(), 202);
    await waitFor(async () => (await details()).results.some((item) => item.canRollback));
    check(digest(await readFile(source)) === encoded, "Wrong bytes after replacement.");
    check(digest(await readFile(output)) === encoded, "Adjacent result lost.");
    check(BigInt((await get("system")).retainedBytes) > 0n, "Missing retained copy.");
    console.log("PASS manual replacement, separate output and retained original");

    stage = "rollback";
    await expand();
    await button(page, "Restore original").click();
    const restore = dialog(page, "Restore this original?");
    await command(page, /^publications\/[^/]+\/rollback$/, () => button(restore, "Restore original").click());
    check(digest(await readFile(source)) === original, "Rollback did not restore original bytes.");
    const retained = (await get("system")).retainedBytes;
    check(retained === String((await readFile(output)).length), "Displaced encode not accounted for.");
    check(!(await details()).canDelete, "Removal available while the retention period is active.");
    console.log("PASS rollback restored exact original bytes and kept the displaced encode under retention");

    stage = "output-only deletion";
    const second = files.find((item) => item.path === other);
    const selectedPath = (await get("files/" + second.id)).results[0].path;
    check(selectedPath.startsWith("Separate.") && !selectedPath.includes("/"), "Unexpected second output path.");
    const sibling = join(root, selectedPath);
    const kept = digest(await readFile(sibling));
    await expand(other);
    await button(page, "Review output deletion").click();
    const selected = dialog(page, "Delete this output?");
    await selected.locator(".deletion-list li").waitFor();
    await layout(page);
    await button(selected, "Cancel").click();
    check(digest(await readFile(sibling)) === kept, "Cancelled preview deleted a file.");
    await button(page, "Review output deletion").click();
    await command(page, /^files\/[^/]+\/delete$/, () => button(selected, "Delete permanently").click());
    check(!(await readdir(root)).includes(selectedPath), "Selected output remains.");
    check(digest(await readFile(join(root, other))) === original, "Deleting an output changed the original.");
    console.log("PASS cancel preview and delete only the selected output");

    stage = "source deletion";
    await expand(other);
    await button(page, "Review source deletion").click();
    const all = dialog(page, "Delete the source and listed outputs?");
    await all.locator(".deletion-list li").waitFor();
    await command(page, /^files\/[^/]+\/delete$/, () => button(all, "Delete permanently").click());
    await page.locator(".detail-body").waitFor({ state: "detached" });
    await button(page, other).waitFor({ state: "detached" });
    check(!(await readdir(root)).includes(other), "Confirmed source still visible.");
    check((await get("files")).total === 1, "Wrong number of sources.");
    check(digest(await readFile(source)) === original, "Unrelated source changed.");
    check(digest(await readFile(output)) === encoded, "Unrelated output changed.");
    check(failures === 0, "The page reported a request or script error.");
    console.log("PASS exact source removal and unaffected neighboring media");
}

try {
    const root = await start();
    await runSuite(root);
} catch (error) {
    console.error("FAIL", stage, error instanceof CheckFailed ? error.message : error.name);
    const location = String(error.stack).match(/publication\.mjs:\d+:\d+/)?.[0];
    if (location) console.error("Location", location);
    process.exitCode = 1;
} finally {
    await browser?.close();
    monitor?.kill("SIGTERM");
}
