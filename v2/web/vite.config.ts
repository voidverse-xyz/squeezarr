import { defineConfig } from "vite";

export default defineConfig({
    resolve: { alias: { "@": new URL("./src", import.meta.url).pathname } },
    build: { license: { fileName: "assets/licenses.txt" } },
    server: { proxy: { "/api": "http://127.0.0.1:3000" } },
});
