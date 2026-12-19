// Copyright 2026, Pulumi Corporation.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

import * as assert from "assert";
import * as fs from "fs";
import * as os from "os";
import * as path from "path";

import { installOfflineGuards, offlineValue, writeOfflineContext } from "../../runtime/offline";

// The real module, which the guards patch (an `import * as` would be a copy).
// eslint-disable-next-line @typescript-eslint/no-require-imports
const cp = require("child_process");

describe("offline previews", () => {
    const saved = { ...process.env };
    const savedCp = { execSync: cp.execSync, spawnSync: cp.spawnSync, exec: cp.exec };
    const savedFetch = (globalThis as any).fetch;

    afterEach(() => {
        process.env = { ...saved };
        Object.assign(cp, savedCp);
        (globalThis as any).fetch = savedFetch;
        (globalThis as any).__pulumiOfflineContext = undefined;
    });

    it("computes values online and takes them from fixtures offline", () => {
        Reflect.deleteProperty(process.env, "PULUMI_OFFLINE");
        assert.strictEqual(
            offlineValue("commit", () => "computed"),
            "computed",
        );
        process.env.PULUMI_OFFLINE = "true";
        process.env.PULUMI_OFFLINE_VALUES = JSON.stringify({ commit: "abc123" });
        assert.strictEqual(
            offlineValue("commit", () => "computed"),
            "abc123",
        );
        assert.throws(() => offlineValue("missing-value", () => "computed"), /no value for "missing-value"/);
    });

    it("blocks the program's processes and network calls, and records them", async () => {
        process.env.PULUMI_OFFLINE = "true";
        installOfflineGuards();
        assert.strictEqual(cp.execSync("git rev-parse HEAD", { encoding: "utf8" }), "");
        const resp = await (globalThis as any).fetch("https://example.com/data");
        assert.strictEqual(resp.status, 503);

        const file = path.join(fs.mkdtempSync(path.join(os.tmpdir(), "offline-")), "ctx.json");
        process.env.PULUMI_OFFLINE_CONTEXT_FILE = file;
        await writeOfflineContext({});
        const ctx = JSON.parse(fs.readFileSync(file, "utf8"));
        const kinds = ctx.sideEffects.map((s: any) => `${s.kind} ${s.target}`);
        assert.deepStrictEqual(kinds, ["process git rev-parse HEAD", "fetch of example.com"]);
    });

    it("leaves processes alone when the network is allowed", () => {
        process.env.PULUMI_OFFLINE = "true";
        process.env.PULUMI_OFFLINE_ALLOW_NETWORK = "true";
        installOfflineGuards();
        assert.strictEqual(cp.execSync, savedCp.execSync);
    });
});
