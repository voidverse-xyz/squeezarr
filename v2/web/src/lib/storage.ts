// Some privacy settings disable browser storage. The app can still use the active tab's React state.
type Store = "localStorage" | "sessionStorage";

export function read(store: Store, key: string) {
    try {
        return window[store].getItem(key);
    } catch {
        return null;
    }
}

export function write(store: Store, key: string, value: string | null) {
    try {
        if (value == null) window[store].removeItem(key);
        else window[store].setItem(key, value);
    } catch {
        // Persistence is optional.
    }
}
