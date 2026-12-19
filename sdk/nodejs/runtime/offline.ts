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

/**
 * Support for offline previews (`pulumi preview --offline`). Providers are mocks in an offline preview, so their side
 * effects never happen. The program's own side effects (network calls, child processes) are rare; offline previews
 * block them and say where they came from, and the program can skip them with {@link isOffline} or take a value from
 * the fixtures file with {@link offlineValue}.
 */

import * as fs from "fs";
import * as nodepath from "path";
import * as nodeurl from "url";

import * as log from "../log";
import { isOffline } from "./settings";

/**
 * Takes a value from the fixtures file's `values` in an offline preview, and computes it otherwise. Use it for values
 * the program gets from the network or another process:
 *
 * ```ts
 * const commit = pulumi.runtime.offlineValue("commit", () => execSync("git rev-parse HEAD").toString().trim());
 * ```
 */
export function offlineValue<T>(name: string, compute: () => T): T {
    if (!isOffline()) {
        return compute();
    }
    const values = offlineValues();
    if (Object.prototype.hasOwnProperty.call(values, name)) {
        return values[name];
    }
    throw new Error(`offline: no value for "${name}"; add it under "values" in the fixtures file (PulumiOffline.yaml)`);
}

let cachedValues: Record<string, any> | undefined;

function offlineValues(): Record<string, any> {
    if (cachedValues === undefined) {
        try {
            cachedValues = JSON.parse(process.env.PULUMI_OFFLINE_VALUES || "{}");
        } catch {
            cachedValues = {};
        }
    }
    return cachedValues!;
}

/**
 * The program's unit-test mocks, if the fixtures file names a module (`mocks: ./tests/mocks.ts`). Offline previews use
 * its `call` for invokes, as `pulumi.runtime.setMocks` does in unit tests.
 *
 * @internal
 */
export function offlineMocks(): { call?: (args: any) => any } | undefined {
    const path = process.env.PULUMI_OFFLINE_MOCKS;
    if (!isOffline() || !path) {
        return undefined;
    }
    const g = globalThis as any;
    if (g.__pulumiOfflineMocks === undefined) {
        const m = require(path);
        g.__pulumiOfflineMocks = m.default ?? m.mocks ?? m;
    }
    return g.__pulumiOfflineMocks;
}

/**
 * Where the program made a call: the first stack frame outside Node.js, the SDK and node_modules.
 */
function callSite(): string {
    const lines = (new Error().stack || "").split("\n").slice(2);
    for (const l of lines) {
        const m = l.match(/\(?([^\s()]+):(\d+):\d+\)?$/);
        if (!m) {
            continue;
        }
        let file = m[1];
        if (file.startsWith("file:")) {
            try {
                file = nodeurl.fileURLToPath(file);
            } catch {
                file = file.replace(/^file:\/*/, "/");
            }
        }
        if (file.startsWith("node:") || file.includes("node_modules") || file.includes("@pulumi/pulumi")) {
            continue;
        }
        if (file.includes(`${nodepath.sep}sdk${nodepath.sep}nodejs${nodepath.sep}`)) {
            continue;
        }
        return `${nodepath.relative(process.cwd(), file)}:${m[2]}`;
    }
    return "unknown location";
}

function blocked(kind: string, target: string): Error {
    const where = callSite();
    const at = programFrame();
    programContext().sideEffects.push({ kind, target, file: at ? at.file : "", line: at ? at.line : 0 });
    const msg =
        `offline: blocked ${kind} ${target} at ${where}; skip it with pulumi.runtime.isOffline(), ` +
        `use pulumi.runtime.offlineValue(), or set allowNetwork: true in PulumiOffline.yaml`;
    log.warn(msg);
    const err: any = new Error(msg);
    err.code = "EOFFLINE";
    return err;
}

/**
 * Blocks the program's network calls and child processes in an offline preview. Each one fails with an error that
 * says where it came from, and is reported as a warning.
 *
 * @internal
 */
export function installOfflineGuards() {
    if (!isOffline() || process.env.PULUMI_OFFLINE_ALLOW_NETWORK === "true") {
        return;
    }
    const { EventEmitter } = require("events");
    const hostOf = (a: any): string => {
        try {
            if (typeof a === "string" || a instanceof URL) {
                return new URL(String(a)).host;
            }
            return (a && (a.hostname || a.host)) || "?";
        } catch {
            return String(a);
        }
    };
    for (const [name, mod] of [
        ["http", require("http")],
        ["https", require("https")],
    ]) {
        for (const fn of ["request", "get"]) {
            mod[fn] = function (a: any) {
                const err = blocked(`${name} request to`, hostOf(a));
                const req = new EventEmitter();
                for (const m of ["end", "write", "setTimeout", "setHeader", "setNoDelay", "setSocketKeepAlive"]) {
                    req[m] = () => req;
                }
                req.destroy = req.abort = () => req;
                setImmediate(() => req.emit("error", err));
                return req;
            };
        }
    }
    (globalThis as any).fetch = async (input: any) => {
        blocked("fetch of", hostOf(input?.url ? input.url : input));
        return new Response(null, { status: 503, statusText: "Blocked in an offline preview" });
    };

    // Processes don't run: sync calls return empty output and async ones exit 0 with none, so the program keeps
    // going and every call is reported.
    const cp = require("child_process");
    const { Readable, Writable } = require("stream");
    const cmdOf = (file: any, args?: any) => [file, ...(Array.isArray(args) ? args : [])].join(" ").slice(0, 80);
    const empty = (opts: any) =>
        typeof opts === "string" || (opts?.encoding && opts.encoding !== "buffer") ? "" : Buffer.alloc(0);
    const argsOf = (a: any, b: any): [any[], any] => (Array.isArray(a) ? [a, b] : [[], a]);
    cp.execSync = (cmd: any, opts?: any) => {
        blocked("process", cmdOf(cmd));
        return empty(opts);
    };
    cp.execFileSync = (file: any, a?: any, b?: any) => {
        const [argv, opts] = argsOf(a, b);
        blocked("process", cmdOf(file, argv));
        return empty(opts);
    };
    cp.spawnSync = (file: any, a?: any, b?: any) => {
        const [argv, opts] = argsOf(a, b);
        blocked("process", cmdOf(file, argv));
        const out = empty(opts);
        return { pid: 0, status: 0, signal: null, stdout: out, stderr: out, output: [null, out, out] };
    };
    const fakeChild = () => {
        const c: any = new EventEmitter();
        c.stdout = Readable.from([]);
        c.stderr = Readable.from([]);
        c.stdin = new Writable({ write: (_c: any, _e: any, cb: any) => cb() });
        c.pid = 0;
        c.kill = () => true;
        setImmediate(() => {
            c.emit("exit", 0, null);
            c.emit("close", 0, null);
        });
        return c;
    };
    for (const fn of ["exec", "execFile", "spawn", "fork"]) {
        cp[fn] = (file: any, ...rest: any[]) => {
            blocked("process", cmdOf(file, Array.isArray(rest[0]) ? rest[0] : []));
            const cb = rest.find((x) => typeof x === "function");
            setImmediate(() => cb?.(null, "", ""));
            return fakeChild();
        };
    }
}

/**
 * What an offline preview records about the program for policies that check code rather than cloud settings: config
 * reads, imports, nondeterministic calls, resources created inside `apply`, invokes and stack outputs. The CLI adds it
 * to what stack policies see.
 *
 * @internal
 */
interface OfflineProgramContext {
    configRead: {
        key: string;
        namespace: string;
        name: string;
        method: string;
        secret: boolean;
        required: boolean;
        found: boolean;
        file: string;
        line: number;
    }[];
    imports: { module: string; package: string; file: string; line: number }[];
    nondeterminism: { call: string; file: string; line: number; column: number }[];
    sideEffects: { kind: string; target: string; file: string; line: number }[];
    createdInApply: string[];
    invokes: string[];
    outputs: { name: string; secret: boolean }[];
    missingConfig: string[];
}

function programContext(): OfflineProgramContext {
    const g = globalThis as any;
    if (!g.__pulumiOfflineContext) {
        g.__pulumiOfflineContext = {
            configRead: [],
            imports: [],
            nondeterminism: [],
            sideEffects: [],
            createdInApply: [],
            invokes: [],
            outputs: [],
            missingConfig: [],
            seen: new Set<string>(),
        };
    }
    return g.__pulumiOfflineContext;
}

function once(key: string): boolean {
    const seen: Set<string> = (programContext() as any).seen;
    if (seen.has(key)) {
        return false;
    }
    seen.add(key);
    return true;
}

/** The program's own file for a stack frame, relative to the project, or undefined for Node.js, the SDK and packages. */
function ownFile(file: string): string | undefined {
    const path = nodepath;
    if (file.startsWith("file:")) {
        try {
            file = nodeurl.fileURLToPath(file);
        } catch {
            return undefined;
        }
    }
    if (!path.isAbsolute(file) || file.includes(`${path.sep}node_modules${path.sep}`)) {
        return undefined;
    }
    const rel = path.relative(process.cwd(), file);
    return rel.startsWith("..") ? undefined : rel;
}

let inFrame = false;

/**
 * The innermost frame in the program's own code. Capturing a stack can load source maps, which calls the hooks below
 * again: those calls aren't recorded.
 */
function programFrame(): { file: string; line: number; column: number } | undefined {
    if (inFrame) {
        return undefined;
    }
    inFrame = true;
    const limit = Error.stackTraceLimit;
    let stack = "";
    try {
        Error.stackTraceLimit = 40;
        stack = new Error().stack || "";
    } finally {
        Error.stackTraceLimit = limit;
        inFrame = false;
    }
    for (const l of stack.split("\n").slice(2)) {
        const m = /\(?((?:file:\/\/)?\/[^():]+):(\d+):(\d+)\)?\s*$/.exec(l);
        const file = m && ownFile(m[1]);
        if (m && file) {
            return { file, line: parseInt(m[2], 10), column: parseInt(m[3], 10) };
        }
    }
    return undefined;
}

let applyStorage: any;
function applyContext(): any {
    if (applyStorage === undefined) {
        const { AsyncLocalStorage } = require("async_hooks");
        const g = globalThis as any;
        g.__pulumiOfflineApply = g.__pulumiOfflineApply || new AsyncLocalStorage();
        applyStorage = g.__pulumiOfflineApply;
    }
    return applyStorage;
}

/**
 * Runs an `apply` callback, marked as such in an offline preview so resources created inside it are reported.
 *
 * @internal
 */
export function offlineRunApply<R>(fn: () => R): R {
    return isOffline() ? applyContext().run(true, fn) : fn();
}

/**
 * Notes a resource the program creates, and whether it does so inside an `apply` callback.
 *
 * @internal
 */
export function offlineNoteResource(type: string, name: string): void {
    if (isOffline() && applyContext().getStore() === true) {
        programContext().createdInApply.push(`${type}::${name}`);
    }
}

/**
 * Notes an invoke the program makes.
 *
 * @internal
 */
export function offlineNoteInvoke(tok: string): void {
    if (isOffline() && once(`invoke\0${tok}`)) {
        programContext().invokes.push(tok);
    }
}

/**
 * Starts recording the program's config reads, imports and nondeterministic calls.
 *
 * @internal
 */
export function startOfflineRecording(): void {
    if (!isOffline()) {
        return;
    }
    const ctx = programContext();

    // Config reads, with where the program reads them.
    const { Config } = require("../config");
    for (const kind of ["", "Boolean", "Number", "Object"]) {
        for (const [method, secret, required] of [
            [`get${kind}`, false, false],
            [`getSecret${kind}`, true, false],
            [`require${kind}`, false, true],
            [`requireSecret${kind}`, true, true],
        ] as [string, boolean, boolean][]) {
            const orig = Config.prototype[method];
            if (typeof orig !== "function") {
                continue;
            }
            Config.prototype[method] = function (this: any, key: string, ...rest: any[]) {
                const at = programFrame();
                const fullKey = `${this.name}:${key}`;
                let found = true;
                try {
                    return orig.call(this, key, ...rest);
                } catch (e) {
                    found = false;
                    throw e;
                } finally {
                    if (at && once(`config\0${fullKey}\0${at.file}:${at.line}`)) {
                        found = found && (this.getImpl ? this.getImpl(key) !== undefined : true);
                        ctx.configRead.push({
                            key: fullKey,
                            namespace: this.name,
                            name: key,
                            method,
                            secret,
                            required,
                            found,
                            file: at.file,
                            line: at.line,
                        });
                    }
                }
            };
        }
    }

    // Imports of packages from the program's own files.
    const Module = require("module");
    const origResolve = Module._resolveFilename;
    // The line comes from the importing file's text: capturing a stack while modules load can recurse.
    const sources = new Map<string, string[]>();
    const importLine = (filename: string, request: string): number => {
        let lines = sources.get(filename);
        if (lines === undefined) {
            try {
                lines = fs.readFileSync(filename, "utf8").split("\n");
            } catch {
                lines = [];
            }
            sources.set(filename, lines!);
        }
        const i = lines!.findIndex((l) => l.includes(`"${request}"`) || l.includes(`'${request}'`));
        return i + 1;
    };
    Module._resolveFilename = function (this: any, ...args: any[]) {
        const resolved = origResolve.apply(this, args);
        try {
            const [request, parent] = args;
            const bare =
                typeof request === "string" &&
                !request.startsWith(".") &&
                !request.startsWith("/") &&
                !request.startsWith("node:");
            const from = bare && parent && parent.filename ? ownFile(parent.filename) : undefined;
            if (from && !Module.builtinModules.includes(request) && once(`import\0${request}\0${from}`)) {
                const pkg = request.startsWith("@") ? request.split("/").slice(0, 2).join("/") : request.split("/")[0];
                ctx.imports.push({
                    module: request,
                    package: pkg,
                    file: from,
                    line: importLine(parent.filename, request),
                });
            }
        } catch {
            // Imports are context only.
        }
        return resolved;
    };

    // Values that differ on every run, called from the program's own code.
    // Only direct calls from the program's code count: the SDK and libraries call these too.
    const wrap = (obj: any, key: string, label: string) => {
        const orig = obj[key];
        if (typeof orig !== "function") {
            return;
        }
        const wrapper = function (this: any, ...args: any[]) {
            const holder: any = {};
            const limit = Error.stackTraceLimit;
            Error.stackTraceLimit = 1;
            Error.captureStackTrace(holder, wrapper);
            Error.stackTraceLimit = limit;
            const m = /\(?((?:file:\/\/)?\/[^():]+):(\d+):(\d+)\)?\s*$/.exec((holder.stack || "").split("\n")[1] || "");
            const file = m && ownFile(m[1]);
            if (m && file && once(`nondet\0${label}\0${file}:${m[2]}`)) {
                ctx.nondeterminism.push({ call: label, file, line: parseInt(m[2], 10), column: parseInt(m[3], 10) });
            }
            return orig.apply(this, args);
        };
        obj[key] = wrapper;
    };
    wrap(Date, "now", "Date.now()");
    wrap(Math, "random", "Math.random()");
    wrap(require("crypto"), "randomUUID", "crypto.randomUUID()");
}

/**
 * Writes what the offline preview recorded, for the CLI, once the program has run.
 *
 * @internal
 */
export async function writeOfflineContext(stackOutputs: any): Promise<void> {
    const file = process.env.PULUMI_OFFLINE_CONTEXT_FILE;
    if (!isOffline() || !file) {
        return;
    }
    const ctx = programContext();
    const { Output } = require("../output");
    for (const name of Object.keys(stackOutputs || {}).sort()) {
        const v = stackOutputs[name];
        const secret = Output.isInstance(v) ? await v.isSecret : false;
        ctx.outputs.push({ name, secret });
    }
    const { policyScanState } = require("./policyScan");
    ctx.missingConfig = [...policyScanState().missingConfig].sort();
    const { seen, ...out } = ctx as any;
    fs.writeFileSync(file, JSON.stringify(out));
}
