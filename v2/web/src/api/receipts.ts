import { read, write } from "../lib/storage.ts";

// MonitorProvider serializes commands. Save only the random key for the current
// tab so reloads can reconcile a lost reply without retaining a request body.
const STORAGE_KEY = "squeezarr.pendingCommand";

export function pendingCommand() {
    const key = read("sessionStorage", STORAGE_KEY);
    return key && /^[a-f0-9]{32}$/.test(key) ? key : undefined;
}

export function rememberCommand(key: string) {
    write("sessionStorage", STORAGE_KEY, key);
}

export function forgetCommand(key: string) {
    if (pendingCommand() === key) write("sessionStorage", STORAGE_KEY, null);
}

export function hasReceipt(path: string) {
    return !path.startsWith("auth/") && path !== "profiles/preview" && !path.endsWith("/deletion");
}
