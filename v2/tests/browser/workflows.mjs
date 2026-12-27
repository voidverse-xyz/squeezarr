import { check } from "./fixture.mjs";
import { button, command, dialog, heading, layout, navigate, processing, signIn } from "./interactions.mjs";

export async function auth(page, config) {
    const [response] = await Promise.all([
        page.waitForResponse((response) => response.url().endsWith("/api/v2/auth/session")),
        page.goto("/"),
    ]);
    const { data } = await response.json();
    check(data.passwordless === config.passwordless, "Auth mode does not match the selected flag.");
    if (!config.passwordless) {
        await heading(page, "Sign in").waitFor();
        await page.getByLabel("Administrator password").fill(config.password + "-wrong");
        await command(page, "auth/login", () => button(page, "Sign in").click(), 401);
        await page.getByText("Incorrect password. Please try again.").waitFor();
        await signIn(page, config.password);
    }
    await heading(page, "Overview").waitFor();
    await page.getByText("Storage ready", { exact: true }).waitFor();
    await page.getByText("Publishing disabled", { exact: true }).waitFor();
    await page.waitForURL("**/dashboard?tab=overview");
    await layout(page);
}

export async function authEnd(page, config) {
    await navigate(page, "Overview");
    if (config.passwordless) {
        check((await button(page, "Sign out").count()) === 0, "A passwordless session offered sign-out.");
        return;
    }
    const revoked = await page.evaluate(async () => {
        const token = sessionStorage.getItem("squeezarr.session");
        const response = await fetch("/api/v2/auth/logout", {
            method: "POST",
            headers: {
                Authorization: "Bearer " + token,
                "Content-Type": "application/json",
                "Idempotency-Key": crypto.randomUUID(),
            },
            body: "{}",
        });
        return response.ok;
    });
    check(revoked, "Could not simulate a server-revoked session.");
    await button(page, "Refresh").click();
    await page.getByText("Your session has expired. Sign in again.").waitFor();
    await signIn(page, config.password);
    await command(page, "auth/logout", () => button(page, "Sign out").click());
    await page.reload();
    await heading(page, "Sign in").waitFor();
    check(await page.evaluate(() => !sessionStorage.getItem("squeezarr.session")), "Session survived logout.");
}

export async function faults(lab) {
    const page = lab.page;
    const alert = page.getByRole("alert");
    lab.offline = true;
    await button(page, "Refresh").click();
    await alert.filter({ hasText: "Updates interrupted" }).waitFor();
    check(await button(page, "Resume").isDisabled(), "Processing remained enabled on stale data.");
    lab.offline = false;
    await button(alert, "Try again").click();
    await alert.waitFor({ state: "hidden" });

    lab.loseCheckReply = true;
    await button(page, "Check storage").click();
    await alert.filter({ hasText: "did not confirm" }).waitFor();
    check(await button(page, "Check storage").isDisabled(), "Unconfirmed command was immediately repeatable.");
    const [receipt] = await Promise.all([
        page.waitForResponse((response) => response.url().endsWith("/api/v2/commands/receipt")),
        button(alert, "Refresh").click(),
    ]);
    check(receipt.ok() && receipt.request().method() === "GET", "Command reconciliation failed.");
    await alert.waitFor({ state: "hidden" });
    await layout(page);
    check(lab.count("POST roots/media/check") === 1, "A lost write reply caused an automatic replay.");
}

export async function workers(page) {
    await navigate(page, "Workers");
    await page.getByRole("heading", { name: "v2-browser", exact: true }).waitFor();
    await page.getByText("Verified encoders", { exact: true }).waitFor();
    for (const label of ["Pause worker", "Resume worker"]) {
        await command(page, "workers/local/pause", () => button(page, label).click());
    }
    await button(page, "Pause worker").waitFor();
    await layout(page);
}

export async function discover(lab, count) {
    const page = lab.page;
    await command(page, "scans", () => button(page, "Scan library").click(), 202);
    await page.getByText("Scan requested. Processing is paused.").waitFor();
    await navigate(page, "Overview");
    await command(page, "roots/media/scan", () => button(page, "Scan folder").click(), 202);
    await processing(page, false);
    try {
        const metric = page.getByRole("link").filter({ hasText: "Total files" }).locator("strong");
        await metric
            .filter({ hasText: new RegExp("^" + count.toLocaleString("en") + "$") })
            .waitFor({ timeout: 90_000 });
        // A Promise is truthy even while its eventual result is false.
        // Wait for the probe result itself before pausing admission.
        const probed = await page.evaluate(async () => {
            const token = sessionStorage.getItem("squeezarr.session");
            const deadline = performance.now() + 90_000;
            while (performance.now() < deadline) {
                const response = await fetch("/api/v2/files?q=Example.mkv&limit=1", {
                    headers: token ? { Authorization: "Bearer " + token } : {},
                    redirect: "error",
                });
                if (!response.ok) return false;
                const row = (await response.json()).data.items[0];
                if (row?.status === "queued" && row.codec === "h264") return true;
                await new Promise((resolve) => setTimeout(resolve, 250));
            }
            return false;
        });
        check(probed, "The H.264 example never reached the encode queue.");
    } finally {
        await processing(page, true);
    }
    await page.getByText("Processing paused. Active jobs can finish.").waitFor();
    await button(page.getByRole("status"), "Close").click();
    await page.locator(".distribution-row").first().waitFor();
    await lab.capture("overview");
}

async function filters(page, resource, options) {
    const form = page.locator(".extra-filters");
    await form.locator("summary").click();
    for (const [key, value] of Object.entries(options)) {
        const field = form.locator('[name="' + key + '"]');
        if (key === "codec") await field.fill(value);
        else await field.selectOption(value);
    }
    const [response] = await Promise.all([
        page.waitForResponse((response) => {
            const url = new URL(response.url());
            return (
                url.pathname === "/api/v2/" + resource &&
                Object.entries(options).every(([key, value]) => url.searchParams.get(key) === value)
            );
        }),
        button(form, "Apply").click(),
    ]);
    check(response.ok(), "Request for scoped filters failed.");
    await layout(page);
    await button(form, "Clear").click();
    await form.locator("summary").click();
}

export async function browse(page, count) {
    await page.goto("/dashbaord?tab=jobs&filter=succeeded");
    await heading(page, "Jobs").waitFor();
    await page.waitForURL("**/dashboard?tab=jobs&filter=succeeded");
    const status = page.getByLabel("Filter by status");
    check((await status.inputValue()) === "succeeded", "Legacy deep link lost the status filter.");
    await status.selectOption("");
    await filters(page, "jobs", { workerId: "local" });
    await status.selectOption("succeeded");
    await page.locator("tr.record button").first().click();
    const history = page.locator(".expanded details").filter({ hasText: "Attempt history" });
    await history.locator("summary").click();
    await history.locator(".history-row").first().waitFor();
    await history.getByRole("combobox").selectOption("oldest");
    await layout(page);
    await status.selectOption("pending");
    async function openExample() {
        if (count > 1) {
            await Promise.all([
                page.waitForResponse((response) => {
                    const url = new URL(response.url());
                    return url.pathname === "/api/v2/jobs" && url.searchParams.get("q") === "Example.mkv";
                }),
                page.getByRole("searchbox").fill("Example.mkv"),
            ]);
        }
        const queued = page.locator("tr.record").filter({ hasText: "Example.mkv" });
        await queued.getByRole("button").first().click();
    }
    await openExample();
    const priority = page.getByRole("spinbutton", { name: "Job priority" });
    const nextPriority = (await priority.inputValue()) === "7" ? "8" : "7";
    await priority.fill(nextPriority);
    await command(page, /^jobs\/[^/]+\/priority$/, () => button(page, "Update priority").click());
    await page.getByText("Job priority updated.", { exact: true }).waitFor();
    await page.reload();
    await openExample();
    check((await priority.inputValue()) === nextPriority, "Priority was not persisted.");
    await layout(page);
    await status.selectOption("");
    await page.locator("tr.record button").first().click();
    await page.locator(".expanded").getByText("Attempts", { exact: true }).waitFor();

    await navigate(page, "Media library");
    await status.selectOption("failed");
    await page.reload();
    await heading(page, "Media library").waitFor();
    check((await status.inputValue()) === "failed", "File filter was lost after reload.");
    await status.selectOption("");
    await page.getByLabel("Sort by").selectOption("size");
    await filters(page, "files", { rootId: "media", codec: "h264", profileId: "default-hevc" });
    const rows = page.locator("tr.record");
    await rows.first().waitFor();
    if (count > 50) {
        await button(page, "Next").click();
        await page.locator(".pager").getByText(/^51–/).waitFor();
        await button(page, "Previous").click();
        await page.locator(".pager").getByText(/^1–/).waitFor();
    }
    const search = page.getByRole("searchbox", { name: "Search by file path" });
    await search.fill("nonexistent-browser-fixture");
    await page.getByText("No matching records", { exact: true }).waitFor();
    await search.fill("Example.mkv");
    await rows.getByText("Example.mkv", { exact: true }).waitFor();
    check((await rows.count()) === 1, "Expected one uniquely named example.");
    await layout(page);
}

export async function singleFile(lab) {
    const page = lab.page;
    const expand = button(page, "Example.mkv");
    await expand.press("Enter");
    const details = page.locator(".detail-body");
    await details.getByText("Movies/Example.mkv", { exact: true }).first().waitFor();
    await details.getByRole("button", { name: /^(Stop|Requeue)$/ }).waitFor();
    for (const title of ["Media streams", "Profile matches", "Recent attempts"]) {
        const section = details.locator("details").filter({ hasText: title });
        await section.locator("summary").click();
        await section.locator(".history-row").first().waitFor();
        await layout(page);
        await section.locator("summary").click();
    }
    await layout(page);
    await lab.capture("details");
    await testDialog(page, details);
    for (let index = 0; index < 2; index++) {
        const action = details.getByRole("button", { name: /^(Stop|Requeue)$/ });
        await action.click();
        const modal = page.getByRole("dialog");
        if (!index) {
            await button(modal, "Cancel").click();
            await action.click();
        }
        await command(page, /^files\/[^/]+\/(stop|requeue)$/, () =>
            modal.getByRole("button", { name: /^(Stop|Requeue)$/ }).click(),
        );
    }
    await expand.click();
    await details.waitFor({ state: "hidden" });
}

// Publication remains disabled in the lab. Simulate only the displayed GPU
// and intercept the trial before it reaches the command allowlist or monitor.
async function testDialog(page, details) {
    const start = button(details, "Test this file");
    await start.waitFor();
    check(await start.isDisabled(), "A test was enabled with publishing disabled.");
    const system = "http://127.0.0.1:5000/api/v2/system";
    const trial = /^http:\/\/127\.0\.0\.1:5000\/api\/v2\/files\/[a-zA-Z0-9_-]+\/test$/;
    const device = {
        id: "simulated",
        vendor: "AMD",
        limit: 1,
        formats: [{ encoder: "hevc_vaapi", backend: "vaapi", bitDepth: 8, pixelFormat: "yuv420p" }],
    };
    const requests = [];
    await page.route(trial, (route) => {
        requests.push(route.request());
        return route.fulfill({
            status: 202,
            json: { success: true, output: "test_requested", data: { jobId: "trial" } },
        });
    });
    // Take a snapshot before interception. A refresh after the trial can
    // otherwise outlive unroute while an asynchronous route.fetch is pending.
    const snapshot = page.waitForResponse(system);
    await button(page, "Refresh").click();
    const json = await (await snapshot).json();
    check(json.data.paused && json.data.publication === "disabled", "Unexpected trial fixture.");
    json.data.publication = "adjacent";
    const local = json.data.workers[0];
    Object.assign(local, { slots: 1, status: "idle", busy: 0, paused: false });
    local.capabilities.devices = [device];
    await page.route(system, (route) => {
        if (route.request().method() !== "GET") return route.fallback();
        return route.fulfill({ json });
    });
    try {
        await button(page, "Refresh").click();
        await start.click();
        const modal = dialog(page, "Test this file");
        const profiles = modal.getByRole("combobox", { name: "Profile", exact: true });
        await profiles.waitFor();
        check(
            (await profiles.locator('option[value="template/balanced-hevc"]').count()) === 1,
            "Balanced trial template missing.",
        );
        await profiles.selectOption("template/balanced-hevc");
        await modal.getByRole("combobox", { name: "Worker and encoder", exact: true }).selectOption("local/simulated");
        const qp = modal.getByLabel("VA-API QP");
        check((await qp.inputValue()) === "26", "Trial did not inherit the balanced QP.");
        await qp.fill("27");
        await layout(page);
        await command(page, /^files\/[^/]+\/test$/, () => button(modal, "Start test").click(), 202);
        await modal.waitFor({ state: "hidden" });
        check(requests.length === 1, "Trial was replayed.");
        const request = requests[0];
        const payload = request.postDataJSON();
        check(
            request.method() === "POST" &&
                /^"[0-9]+"$/.test(request.headers()["if-match"]) &&
                payload.profileId === "balanced-hevc" &&
                payload.template &&
                payload.workerId === "local" &&
                payload.deviceId === device.id &&
                payload.quality?.vaapiQp === 27 &&
                !("replace" in payload),
            "Wrong trial request.",
        );
    } finally {
        await page.unroute(system);
        await page.unroute(trial);
    }
    await button(page, "Refresh").click();
    await details.getByText(/Pause processing and wait/).waitFor();
}

export async function batch(lab) {
    const page = lab.page;
    const checkbox = page.getByRole("checkbox", { name: "Select eligible files on this page" });
    for (const stale of [true, false, false]) {
        await checkbox.check();
        const action = /^(Stop|Requeue) \(1\)$/;
        await page.getByRole("button", { name: action }).click();
        const confirmation = page.getByRole("dialog");
        await confirmation.getByText("media · Movies/Example.mkv", { exact: true }).waitFor();
        lab.staleSelection = stale;
        await command(page, "files/batch", () => confirmation.getByRole("button", { name: action }).click());
        const result = dialog(page, "Batch results");
        await result.getByText(stale ? "Changes applied · 0 of 1" : "Changes applied · 1 of 1").waitFor();
        if (stale) await result.getByText("The status changed.", { exact: false }).waitFor();
        await button(result, "Close").last().click();
        check(!(await checkbox.isChecked()), "Batch selection did not clear.");
    }
}

export async function profile(lab) {
    const page = lab.page;
    await navigate(page, "Profiles");
    const balanced = page.locator(".templates > div").filter({ hasText: "Balanced HEVC" });
    await button(balanced, "Use template").click();
    const editor = dialog(page, "Create profile");
    for (const [field, expected] of Object.entries({
        codec: "hevc",
        bitDepth: "8",
        vaapiQp: "26",
        minSSIM: "0.94",
        minSampleSSIM: "0.88",
        minSavingsPercent: "25",
    })) {
        check(
            (await editor.locator('[name="' + field + '"]').inputValue()) === expected,
            "Incorrect balanced " + field,
        );
    }
    check(await editor.locator('[name="requireBT709"]').isChecked(), "Missing BT.709 requirement.");
    await editor.getByLabel("VA-API QP").fill("27");
    await layout(page);
    await button(editor, "Cancel").click();
    const name = "Browser fixture " + crypto.randomUUID();
    const edited = name + " edited";
    const card = page.locator("article.profile").filter({ hasText: name });
    await button(page, "Use template").first().click();
    const form = dialog(page, "Create profile");
    const input = form.getByLabel("Profile name");
    check(!(await form.getByLabel("Enabled", { exact: true }).isChecked()), "Template was enabled by default.");
    await command(page, "profiles/preview", () => button(form, "Preview").click());
    const preview = dialog(page, "Preview matches");
    await preview.locator(".preview-row").first().waitFor();
    await layout(page);
    await lab.capture("preview");
    await button(preview, "Close").click();
    await input.fill(name);
    lab.staleSettings = true;
    await command(page, "settings", () => button(form, "Save changes").click(), 409);
    await form.getByRole("alert").filter({ hasText: "Settings changed in another session." }).waitFor();
    check((await input.inputValue()) === name, "Profile edits were lost after a conflict.");
    await command(page, "settings", () => button(form, "Save changes").click());
    await card.getByText("Disabled", { exact: true }).waitFor();
    await button(card, "Enable").click();
    const confirm = dialog(page, "Enable in-place replacement?");
    await confirm.getByText("Publishing disabled").waitFor();
    await button(confirm, "Cancel").click();
    await button(card, "Edit profile").click();
    const update = dialog(page, "Edit profile");
    await update.getByLabel("Profile name").fill(edited);
    await update.locator('select[name="acceleration"]').selectOption("preferred");
    await update.locator('select[name="codec"]').selectOption("hevc");
    await update.locator('select[name="bitDepth"]').selectOption("10");
    await update.getByLabel("VA-API QP").fill("27");
    await update.locator('[name="ssim"]').check();
    await update.locator('[name="minSSIM"]').fill("0.91");
    await command(page, "settings", () => button(update, "Save changes").click());
    await card.getByText(edited, { exact: true }).waitFor();
    await card.getByText("Prefer hardware with CPU fallback").waitFor();
    await button(card, "Edit profile").click();
    check(
        (await update.locator('select[name="acceleration"]').inputValue()) === "preferred",
        "Lost acceleration policy.",
    );
    check((await update.locator('select[name="bitDepth"]').inputValue()) === "10", "Lost 10-bit selection.");
    check((await update.getByLabel("VA-API QP").inputValue()) === "27", "Lost QP.");
    check((await update.locator('[name="minSSIM"]').inputValue()) === "0.91", "Lost SSIM threshold.");
    await button(update, "Cancel").click();
    await button(card, "Delete " + edited).click();
    const remove = dialog(page, "Delete this profile?");
    await command(page, "settings", () => button(remove, "Delete").click());
    await card.waitFor({ state: "detached" });
}

export async function responsive(page) {
    await page.setViewportSize({ width: 820, height: 1024 });
    await navigate(page, "Storage");
    await page.getByText("Estimated pre-encode size", { exact: true }).waitFor();
    await page.getByText("No conversions yet", { exact: true }).waitFor();
    await layout(page);
    await navigate(page, "Event log");
    await page.locator("tr.record button").first().click();
    await page.locator(".expanded").waitFor();
    await layout(page);

    await page.setViewportSize({ width: 390, height: 844 });
    await navigate(page, "Settings");
    await page.getByLabel("Language").selectOption("es");
    await heading(page, "Ajustes").waitFor();
    await page.reload();
    await heading(page, "Ajustes").waitFor();
    await layout(page);
    await navigate(page, "Biblioteca", "Abrir navegación");
    await page.locator("tr.record").first().waitFor();
    await layout(page);
    await navigate(page, "Perfiles", "Abrir navegación");
    await button(page, "Usar plantilla").first().click();
    await page.getByRole("dialog").waitFor();
    await layout(page);
    await page.keyboard.press("Escape");
    await page.setViewportSize({ width: 320, height: 700 });
    await navigate(page, "Nodos", "Abrir navegación");
    await layout(page);
    await navigate(page, "Resumen", "Abrir navegación");
    await layout(page);
    await navigate(page, "Ajustes", "Abrir navegación");
    await page.getByLabel("Idioma").selectOption("en");
    await heading(page, "Settings").waitFor();
    await page.setViewportSize({ width: 1360, height: 850 });
}
