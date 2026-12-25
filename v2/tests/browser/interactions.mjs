import { check } from "./fixture.mjs";

export const button = (scope, name) => scope.getByRole("button", { name, exact: true });
export const heading = (page, name) => page.getByRole("heading", { name, exact: true, level: 1 });
export const dialog = (page, name) => page.getByRole("dialog", { name, exact: true });

export async function navigate(page, title, menu = "Open navigation") {
    if (page.viewportSize().width <= 1060) await button(page, menu).click();
    await page.getByRole("navigation").getByRole("link", { name: title, exact: true }).click();
    await heading(page, title).waitFor();
    await page.getByRole("dialog").waitFor({ state: "hidden" });
}

export async function command(page, path, trigger, expected = 200) {
    const [response] = await Promise.all([
        page.waitForResponse((response) => {
            const endpoint = new URL(response.url()).pathname.slice("/api/v2/".length);
            return (
                response.request().method() !== "GET" &&
                (typeof path === "string" ? endpoint === path : path.test(endpoint))
            );
        }),
        trigger(),
    ]);
    check(response.status() === expected, "Unexpected response to a browser action.");
    const { success } = await response.json();
    check(success === response.ok(), "Response envelope disagreed with the HTTP status.");
}

export async function layout(page) {
    const fits = await page.evaluate(async () => {
        await document.fonts.ready;
        const visible = [document.documentElement, ...document.querySelectorAll("dialog[open], main, table")];
        return visible.every((node) => node.scrollWidth <= node.clientWidth + 1);
    });
    check(fits, "A page or open dialog overflows horizontally.");
}

export async function processing(page, paused) {
    const action = paused ? "Pause" : "Resume";
    await button(page, action).click();
    const modal = dialog(page, action + " processing");
    await command(page, "processing", () => button(modal, action).click());
    await button(page, paused ? "Resume" : "Pause").waitFor();
}

export async function signIn(page, password) {
    await page.getByLabel("Administrator password").fill(password);
    await command(page, "auth/login", () => button(page, "Sign in").click());
    await heading(page, "Overview").waitFor();
}
