import { lstat, readFile } from "node:fs/promises";
import { parseArgs } from "node:util";
import { chromium } from "playwright";

const origin = "http://127.0.0.1:5000";
const api = "/api/v2/";
const worker = "v2-browser";
const marker = "/tmp/media/.squeezarr-root";
const example = "/tmp/media/Movies/Example.mkv";

export class CheckFailed extends Error {}

export function check(value, message) {
    if (!value) throw new CheckFailed(message);
}

export async function options() {
    const { values } = parseArgs({
        options: {
            passwordless: { type: "boolean" },
            password: { type: "boolean" },
            screenshots: { type: "boolean" },
            "expect-files": { type: "string", default: "1" },
        },
    });
    const count = Number(values["expect-files"]);
    check(Boolean(values.passwordless) !== Boolean(values.password), "Choose --passwordless or --password.");
    check(Number.isSafeInteger(count) && count > 0, "Provide a positive --expect-files value.");
    const password = process.env.SQUEEZARR_TEST_PASSWORD;
    delete process.env.SQUEEZARR_TEST_PASSWORD;
    check(!values.password || password?.trim(), "--password requires SQUEEZARR_TEST_PASSWORD in the lab.");
    check((await lstat("/tmp/media")).isDirectory(), "The synthetic media root is missing.");
    check((await lstat(marker)).isFile() && (await readFile(marker, "utf8")) === worker + "\n", "Wrong lab marker.");
    check((await lstat(example)).isFile(), "The Example.mkv fixture is missing.");
    return { passwordless: Boolean(values.passwordless), password, count, screenshots: values.screenshots };
}

const sessionWrites = new Set(["POST auth/login", "POST auth/logout"]);
const commands = new Set([
    "POST roots/media/check",
    "POST roots/media/scan",
    "POST scans",
    "PUT processing",
    "PUT workers/local/pause",
    "POST profiles/preview",
    "PUT settings",
    "POST files/batch",
]);

// Route every request, including requests from the app itself, through a lab-only boundary.
export class Lab {
    #verified = false;
    #violations = 0;
    #pageErrors = 0;
    #keys = new Set();
    #requests = new Map();

    offline = false;
    loseCheckReply = false;
    staleSelection = false;
    staleSettings = false;

    async open() {
        this.browser = await chromium.launch({ args: ["--no-sandbox"] });
        const context = await this.browser.newContext({
            baseURL: origin,
            viewport: { width: 1360, height: 850 },
            serviceWorkers: "block",
            acceptDownloads: false,
        });
        context.setDefaultTimeout(10_000);
        await context.exposeBinding("reportPolicyViolation", () => this.#violations++);
        await context.addInitScript(() => {
            document.addEventListener("securitypolicyviolation", () => window.reportPolicyViolation());
        });
        await context.route("**/*", async (route) => {
            try {
                await this.#handle(route);
            } catch {
                this.#violations++;
                await route.abort().catch(() => {});
            }
        });
        this.page = await context.newPage();
        this.page.on("pageerror", () => this.#pageErrors++);
        this.page.on("response", (response) => {
            const { pathname } = new URL(response.url());
            if (response.status() < 400 || response.status() === 401) return;
            if (response.status() === 409 && pathname === "/api/v2/settings") return;
            this.#pageErrors++;
        });
        this.page.on("console", (message) => {
            if (message.type() === "error" && !message.text().startsWith("Failed to load resource")) {
                this.#pageErrors++;
            }
        });
        return this.page;
    }

    async #handle(route) {
        const request = route.request();
        const url = new URL(request.url());
        check(url.origin === origin, "Only the loopback monitor is allowed.");
        const path = url.pathname.slice(api.length);
        const method = request.method();
        if (method === "GET") {
            if (path === "system" && this.offline) return route.abort();
            return route.continue();
        }

        const command = method + " " + path;
        const fileAction = /^POST files\/[a-zA-Z0-9_-]+\/(stop|requeue)$/.test(command);
        const priority = /^PUT jobs\/[a-zA-Z0-9_-]+\/priority$/.test(command);
        const permitted =
            sessionWrites.has(command) || (this.#verified && (commands.has(command) || fileAction || priority));
        check(url.pathname.startsWith(api) && permitted, "Blocked a write outside the fixture scope.");
        const headers = request.headers();
        const key = headers["idempotency-key"];
        check(key && !this.#keys.has(key), "A write key was absent or reused.");
        this.#keys.add(key);
        if (fileAction || priority || path === "settings") {
            check(/^"[0-9]+"$/.test(headers["if-match"]), "Expected a quoted revision.");
        }

        this.#requests.set(command, this.count(command) + 1);
        if (this.loseCheckReply && command === "POST roots/media/check") {
            this.loseCheckReply = false;
            const response = await route.fetch({ maxRedirects: 0 });
            check(response.ok(), "The lab storage check failed before the reply could be dropped.");
            return route.abort();
        }
        if (this.staleSelection && command === "POST files/batch") {
            this.staleSelection = false;
            const data = request.postDataJSON();
            data.items[0].revision++;
            return route.continue({ postData: JSON.stringify(data) });
        }
        if (this.staleSettings && command === "PUT settings") {
            this.staleSettings = false;
            const data = request.postDataJSON();
            data.revision++;
            headers["if-match"] = '"' + data.revision + '"';
            return route.continue({ headers, postData: JSON.stringify(data) });
        }
        return route.continue();
    }

    count(command) {
        return this.#requests.get(command) ?? 0;
    }

    // Keep the bearer token in the page. Never transfer or print session material.
    async verify() {
        const verified = await this.page.evaluate(async (expectedWorker) => {
            const token = sessionStorage.getItem("squeezarr.session");
            const response = await fetch("/api/v2/system", {
                headers: token ? { Authorization: "Bearer " + token } : {},
                redirect: "error",
            });
            if (!response.ok) return false;
            const { data } = await response.json();
            const [root] = data.roots;
            const [node] = data.workers;
            return (
                data.paused === true &&
                data.publication === "disabled" &&
                data.roots.length === 1 &&
                root.id === "media" &&
                root.name === "Media" &&
                root.path === "/data" &&
                root.status === "healthy" &&
                data.workers.length === 1 &&
                node.id === "local" &&
                node.name === expectedWorker &&
                node.paused === false
            );
        }, worker);
        check(verified, "Expected the paused, healthy, publication-disabled browser fixture and one local worker.");
        this.#verified = true;
    }

    assertClean() {
        check(this.#violations === 0, "A request guard or content security policy failed.");
        check(this.#pageErrors === 0, "The page reported a console error or uncaught exception.");
    }

    async close() {
        await this.browser?.close();
    }

    async capture(name) {
        if (!this.screenshots || !this.#verified) return;
        const page = this.page;
        check((await page.locator('input[type="password"]').count()) === 0, "Unexpected login form.");
        await page.evaluate(() => document.fonts.ready);
        const viewport = page.viewportSize();
        if (name === "overview") {
            const height = await page.evaluate(() => document.documentElement.scrollHeight);
            await page.setViewportSize({ ...viewport, height });
        }
        await page.mouse.move(0, 0);
        await page.screenshot({ path: "/tmp/browser/screenshots/" + name + ".png", animations: "disabled" });
        await page.setViewportSize(viewport);
    }
}
