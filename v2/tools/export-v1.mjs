// Run under Node in a disposable v1 image. The only database we open is a
// private copy of a stopped snapshot. The v1 application never starts.
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { once } from "node:events";
import * as fs from "node:fs/promises";
import { networkInterfaces } from "node:os";
import { join } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import mongoose from "mongoose";

const source = "/snapshot/mongodb";
const output = "/config/export";
const collections = ["settings", "files", "jobs"];

async function inspectSource() {
    const mounts = (await fs.readFile("/proc/self/mountinfo", "utf8")).split("\n").map((row) => row.split(" "));
    const snapshots = mounts.filter((fields) => fields[4] === "/snapshot" || fields[4]?.startsWith("/snapshot/"));
    assert.equal(snapshots.length, 1);
    assert(snapshots[0][5].split(",").includes("ro"));
    assert.equal(snapshots[0][4], "/snapshot");
    assert(
        Object.values(networkInterfaces())
            .flat()
            .every((addr) => addr.internal),
    );
    assert((await fs.lstat(source)).isDirectory());
    assert((await fs.lstat(join(source, "WiredTiger"))).isFile());
    const lock = await fs.lstat(join(source, "mongod.lock"));
    assert(lock.isFile() && lock.size === 0);

    // Detect a source changed during copying. A stopped container or a frozen,
    // consistent snapshot is still required for the entire operation.
    const records = [];
    for (const name of (await fs.readdir(source, { recursive: true })).sort()) {
        const st = await fs.lstat(join(source, name), { bigint: true });
        assert(st.isFile() || st.isDirectory());
        records.push([name, st.ino, st.size, st.mtimeNs, st.ctimeNs]);
    }
    return records;
}

async function writeCollection(db, name, directory) {
    const rows = db.collection(name);
    const file = await fs.open(join(directory, name + ".json"), "wx", 0o600);
    let count = 0;
    try {
        for await (const doc of rows.find({}, { promoteLongs: false }).sort({ _id: 1 }).batchSize(128)) {
            // Relaxed JSON must not silently round an out-of-range BSON long.
            const raw = JSON.stringify(doc, (_, value) => {
                if (value instanceof mongoose.mongo.Long) {
                    const number = value.toNumber();
                    assert(Number.isSafeInteger(number));
                    return number;
                }
                if (typeof value === "number") {
                    assert(Number.isFinite(value));
                    if (Number.isInteger(value)) assert(Number.isSafeInteger(value));
                }
                return value;
            });
            await file.writeFile(raw + "\n");
            count++;
        }
        assert.equal(count, await rows.countDocuments());
        if (name === "settings") assert.equal(count, 1);
        await file.sync();
    } finally {
        await file.close();
    }
    return count;
}

async function exportCopy() {
    process.umask(0o077);
    assert.equal(process.getuid(), 1000);
    assert.deepEqual(await fs.readdir("/config"), []);
    const before = await inspectSource();
    const temp = await fs.mkdtemp("/tmp/legacy-");
    const database = join(temp, "mongodb");
    await fs.cp(source, database, { recursive: true, force: false, errorOnExist: true });
    assert.deepEqual(await inspectSource(), before);
    const staging = await fs.mkdtemp("/config/.partial-");
    const child = spawn(
        "mongod",
        ["--dbpath", database, "--bind_ip", "127.0.0.1", "--port", "27017", "--nounixsocket"],
        {
            stdio: "ignore",
        },
    );
    const exited = once(child, "exit");
    const client = new mongoose.mongo.MongoClient("mongodb://127.0.0.1:27017/squeezarr", {
        serverSelectionTimeoutMS: 30000,
    });
    const counts = {};
    try {
        await client.connect();
        assert.equal(child.exitCode, null);
        const db = client.db();
        for (const name of collections) counts[name] = await writeCollection(db, name, staging);
    } finally {
        await client.close();
        if (child.exitCode === null) child.kill("SIGTERM");
        const [code] = await Promise.race([exited, delay(30000, [-1], { ref: false })]);
        if (code === -1) child.kill("SIGKILL");
        assert.equal(code, 0);
    }
    assert.deepEqual(await inspectSource(), before);
    await fs.rename(staging, output);
    process.stdout.write(JSON.stringify(counts) + "\n");
}

exportCopy().catch(() => {
    // Driver and filesystem errors can contain private metadata or paths.
    process.stderr.write(
        "Export failed. Check the isolated snapshot, clean shutdown, space and fresh output volume.\n",
    );
    process.exitCode = 1;
});
