export const pages = ["overview", "files", "jobs", "workers", "profiles", "stats", "logs", "settings"] as const;
export type Page = (typeof pages)[number];

export function route(url: URL) {
    const tab = url.searchParams.get("tab");
    const dashboardPage = pages.find((page) => page === tab) ?? "overview";
    const page = url.pathname.replace(/\/$/, "") === "/settings" ? "settings" : dashboardPage;
    return { page, filter: url.searchParams.get("filter") || "" };
}

export function link(page: Page, filter?: string) {
    if (page === "settings") return "/settings";
    const parameters = new URLSearchParams({ tab: page });
    if (filter) parameters.set("filter", filter);
    return "/dashboard?" + parameters;
}
