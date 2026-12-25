// Build a complete synthetic v1 export and exercise both importer modes.
// This test has no production connection, media path or credential inputs.
import { execFile, spawn } from "node:child_process";
import { randomUUID } from "node:crypto";
import { mkdir, mkdtemp, open, readdir, statfs, writeFile } from "node:fs/promises";
import { join, resolve } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { promisify } from "node:util";
import { chromium } from "playwright";
import { check, CheckFailed } from "./fixture.mjs";
import { button, layout } from "./interactions.mjs";

const run = promisify(execFile);
const build = resolve(process.env.SQUEEZARR_TEST_BUILD || "/app");
const total = 50_000;
const history = 5;
const bytes = 40_000_000_000;
const baseURL = "http://127.0.0.1:5018";
const marker = randomUUID();
let monitor;
let browser;
let stage = "preconditions";

async function generate(dir) {
    const root = join(dir, "export");
    const mapping = join(dir, "roots.json");
    await mkdir(root);
    await writeFile(mapping, JSON.stringify([{ id: "media", marker, path: "/archive", virtualPath: "/data" }]));
    await writeFile(join(root, "settings.json"), JSON.stringify({ settingsId: "main", processingPaused: false }));
    const files = await open(join(root, "files.json"), "wx");
    const jobs = await open(join(root, "jobs.json"), "wx");
    try {
        for (let start = 0; start < total; start += 500) {
            const rows = [];
            const attempts = [];
            for (let i = start; i < start + 500; i++) {
                const fileId = "clip-" + String(i).padStart(5, "0");
                const path = "/archive/movies/" + fileId + ".mkv";
                const addedAt = 1_700_000_000_000 + i * 60_000;
                rows.push(JSON.stringify({ fileId, path, status: "ignored", size: bytes, addedAt }));
                for (let index = 0; index < history; index++) {
                    const createdAt = addedAt + index * 10_000;
                    attempts.push(
                        JSON.stringify({
                            jobId: fileId + "-" + index,
                            type: "PROBE_FILE",
                            payload: { fileId },
                            status: "done",
                            createdAt,
                            startedAt: createdAt + 1000,
                            finishedAt: createdAt + 2000,
                        }),
                    );
                }
            }
            await files.writeFile(rows.join("\n") + "\n");
            await jobs.writeFile(attempts.join("\n") + "\n");
        }
    } finally {
        await files.close();
        await jobs.close();
    }
    return ["-source", root, "-roots", mapping];
}

async function convert(args) {
    const started = performance.now();
    const result = await run(join(build, "squeezarr-import"), args, {
        timeout: 600000,
        env: { PATH: "/usr/bin:/bin", GOMEMLIMIT: "420MiB", GOMAXPROCS: "2" },
    });
    const report = JSON.parse(result.stdout);
    check(report.verified && report.forcedPause && !Object.keys(report.blockers).length, "Reconciliation failed.");
    console.log(
        "PASS",
        report.mode,
        "for",
        total,
        "files and",
        total * history,
        "jobs in",
        ((performance.now() - started) / 1000).toFixed(1),
        "seconds",
    );
    return report.manifestSha256;
}

async function get(path) {
    const response = await fetch(baseURL + "/api/v2/" + path, {
        redirect: "error",
        signal: AbortSignal.timeout(10000),
    });
    check(response.ok, "List read failed.");
    return (await response.json()).data;
}

async function verifyLists(path, expected) {
    const times = [];
    const ids = new Set();
    let cursor = "";
    for (let page = 0; page < 21; page++) {
        const query = new URLSearchParams({ limit: "50", cursor });
        const started = performance.now();
        const result = await get(path + "?" + query);
        times.push(performance.now() - started);
        check(result.total === expected && result.items.length === 50, "Wrong total or unbounded page.");
        for (const row of result.items) {
            check(!ids.has(row.id), "Duplicate across pages.");
            ids.add(row.id);
        }
        cursor = result.nextCursor;
        check(cursor, "Missing continuation cursor.");
    }
    const first = times.shift();
    times.sort((a, b) => a - b);
    console.log(
        "PASS",
        path,
        ids.size,
        "distinct rows, first",
        first.toFixed(1),
        "ms, warm p95",
        times[18].toFixed(1),
        "ms",
    );
}

async function checkBrowser() {
    browser = await chromium.launch({ args: ["--no-sandbox"] });
    const page = await browser.newPage({ baseURL, viewport: { width: 1360, height: 850 } });
    page.setDefaultTimeout(15000);
    const failures = [];
    page.on("response", (response) => {
        if (response.status() >= 400) failures.push(response.status());
    });
    page.on("pageerror", () => failures.push(0));
    await page.goto("/");
    await page.getByText("Review only", { exact: true }).waitFor();
    await page.getByText("1.78 PB", { exact: true }).waitFor();
    check(await button(page, "Resume").isDisabled(), "Review mode enabled processing.");
    for (const tab of ["files", "jobs"]) {
        await page.goto("/dashboard?tab=" + tab);
        await page.locator("tr.record").first().waitFor();
        await button(page, "Next").click();
        await page.locator(".pager").getByText(/^51–/).waitFor();
        await page.getByRole("searchbox").fill("clip-12345");
        await page.locator("tr.record").getByText("clip-12345.mkv").first().waitFor();
        check(
            (await page.locator("tr.record").count()) === (tab === "files" ? 1 : history),
            "Wrong search result count.",
        );
        await layout(page);
    }
    check(!failures.length, "Page or API error.");
    console.log("PASS live review-only UI, byte format, paging and search");
}

try {
    check(process.env.SQUEEZARR_TEST_MEDIA === "1", "Set the explicit test media flag.");
    check(
        process.getuid() !== 0 && (await readdir("/sys/class/net")).join() === "lo",
        "Requires an offline non-root lab.",
    );
    const fs = await statfs("/tmp");
    check(fs.bavail * fs.bsize > 2000 * 1024 ** 2, "Need more than 2000 MiB free for this fixture.");
    const dir = await mkdtemp("/tmp/squeezarr-scale-");
    stage = "export generation";
    const args = await generate(dir);
    stage = "dry run";
    const expected = await convert(args);
    stage = "review import";
    const target = join(dir, "catalog");
    check(
        (await convert([...args, "-apply", "-manifest", expected, "-target", target])) === expected,
        "Manifest changed.",
    );
    stage = "review startup";
    const root = join(dir, "empty");
    await mkdir(root);
    monitor = spawn(join(build, "squeezarr"), [], {
        stdio: "ignore",
        env: {
            PATH: "/usr/bin:/bin",
            PORT: "5018",
            CONFIG_DIR: target,
            FRONTEND_DIR: join(build, "web"),
            DATA_DIR: root,
            NODE_NAME: marker,
            SQUEEZARR_ROOT_MARKER: marker,
            SQUEEZARR_PASSWORDLESS: "true",
            SQUEEZARR_RUNNER_TOKEN: randomUUID(),
        },
    });
    let status;
    for (let n = 0; n < 100 && !status; n++) {
        await delay(100);
        status = await get("system").catch(() => null);
    }
    check(status?.workers[0].name === marker && status?.paused && status?.reviewOnly, "Review gate bypassed.");
    check(status.counts.total === total && status.bytes === String(bytes * total), "Unexpected catalog totals.");
    stage = "paged queries";
    await verifyLists("files", total);
    await verifyLists("jobs", total * history);
    stage = "browser checks";
    await checkBrowser();
} catch (error) {
    console.error("FAIL", stage, error instanceof CheckFailed ? error.message : error.name);
    const location = String(error.stack).match(/scale\.mjs:\d+:\d+/)?.[0];
    if (location) console.error("Location", location);
    process.exitCode = 1;
} finally {
    await browser?.close();
    monitor?.kill("SIGTERM");
}
