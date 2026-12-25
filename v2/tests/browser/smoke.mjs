import { CheckFailed, Lab, options } from "./fixture.mjs";
import * as flows from "./workflows.mjs";

const lab = new Lab();
let stage = "lab prerequisites";

async function step(title, run) {
    stage = title;
    await run();
    lab.assertClean();
    console.log("PASS", title);
}

try {
    const config = await options();
    lab.screenshots = config.screenshots;
    const page = await lab.open();
    await step("authentication and desktop overview", () => flows.auth(page, config));
    await step("fixture identity and publication policy", () => lab.verify());
    await step("offline refresh and lost mutation reply", () => flows.faults(lab));
    await step("worker pause and resume", () => flows.workers(page));
    await step("paused scan and processing controls", () => flows.discover(lab, config.count));
    await step("deep links, filtering, sorting and search", () => flows.browse(page, config.count));
    await step("file details, stop and requeue", () => flows.singleFile(lab));
    await step("page selection and stale batch result", () => flows.batch(lab));
    await step("disabled template preview, conflict and profile lifecycle", () => flows.profile(lab));
    await step("tablet, mobile, logs and Spanish persistence", () => flows.responsive(page));
    await step("final pause and worker check", () => lab.verify());
    await step("session expiry and sign-out behavior", () => flows.authEnd(page, config));
} catch (error) {
    // Driver errors can include the page contents or form values. Print only controlled diagnostics.
    console.error("FAIL", stage, error instanceof CheckFailed ? error.message : error.name);
    const source = String(error.stack).match(/(?:workflows|interactions|fixture|smoke)\.mjs:\d+:\d+/)?.[0];
    if (source) console.error("Location", source);
    process.exitCode = 1;
} finally {
    await lab.close();
}
