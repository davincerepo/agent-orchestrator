// @vitest-environment node
import { execFileSync } from "node:child_process";
import {
	existsSync,
	mkdirSync,
	mkdtempSync,
	readFileSync,
	readdirSync,
	rmSync,
	symlinkSync,
	writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { pathToFileURL } from "node:url";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
	archiveExtraction,
	createWorkDirectory,
	npmInvocation,
	patchClaudeBackgroundTasks,
	patchClaudeCompactionStatus,
	patchClaudeContextUsage,
	patchClaudeHibernationCheck,
	patchClaudeRetryDetails,
	pruneNodeDistribution,
	runtimeSourceFiles,
} from "./build-acp-runtime-helpers.mjs";

const temporaryDirectories = [];
const nativeRuntimeRoot = join(import.meta.dirname, "../resources/acp-runtime/node_modules/@agentclientprotocol/claude-agent-acp");
const nativeAdapterAvailable = existsSync(join(nativeRuntimeRoot, "dist/context-compaction.js"));

afterEach(() => {
	vi.useRealTimers();
	for (const directory of temporaryDirectories.splice(0)) {
		rmSync(directory, { recursive: true, force: true });
	}
});

function backgroundHarness() {
	const path = join(temporaryDirectory(), "tasks.js");
	writeFileSync(path, `function dispatch(session, message) { switch(message.subtype ?? message.type) {
		case "task_started": break; case "task_updated": break;
		case "task_notification": break; case "background_tasks_changed": break;
		case "user":
		case "assistant": { break; }
	} }
	connection.onRequest(GOAL_CONTROL_METHOD, { parse: parseGoalRequest }, (ctx) => agent.goal(ctx.params));`);
	expect(patchClaudeBackgroundTasks(path)).toBe(true);
	expect(patchClaudeBackgroundTasks(path)).toBe(false);
	const handlers = new Map();
	const connection = { onRequest(method, _parser, handler) { handlers.set(method, handler); return connection; } };
	const session = {};
	const dispatch = new Function("connection", "agent", "GOAL_CONTROL_METHOD", "parseGoalRequest", "RequestError", `${readFileSync(path, "utf8")}\nreturn dispatch;`)(
		connection, { sessions: { native: session } }, "goal", p => p,
		{ invalidParams: (_data, message) => new Error(message), methodNotFound: message => new Error(message), internalError: (data, message) => Object.assign(new Error(message), { data }) },
	);
	const call = (method, params = {}) => handlers.get(`_ao/session/${method}`)({ params: { sessionId: "native", ...params } });
	return { session, dispatch: message => dispatch(session, message), call };
}

describe("Claude 0.93 AO background extensions", () => {
	it("uses the full background set, excludes foreground and ambient work, and rejects stale runs", () => {
		const h = backgroundHarness();
		expect(() => h.call("background_tasks")).toThrow("snapshot unavailable");
		h.dispatch({ subtype: "task_started", task_id: "foreground", task_type: "local_bash" });
		h.dispatch({ subtype: "background_tasks_changed", tasks: [
			{ task_id: "shell", run_id: "new", task_type: "local_bash", description: "Build" },
			{ task_id: "ambient", task_type: "local_agent", ambient: true },
		] });
		expect(h.call("background_tasks").tasks).toMatchObject([{ id: "shell", state: "running", kind: "shell", stoppable: true }]);
		h.dispatch({ subtype: "task_notification", task_id: "shell", run_id: "old", status: "completed" });
		expect(h.call("background_tasks").tasks[0].state).toBe("running");
		h.dispatch({ subtype: "task_notification", task_id: "shell", run_id: "new", status: "completed" });
		h.dispatch({ subtype: "task_notification", task_id: "shell", run_id: "new", status: "completed" });
		expect(h.call("background_tasks").tasks).toMatchObject([{ id: "shell", state: "completed", stoppable: false }]);
	});

	it("only reads the output file Claude named and keeps the launching command", async () => {
		const h = backgroundHarness();
		const outputPath = join(temporaryDirectory(), "shell.output");
		writeFileSync(outputPath, "first\nlast\n");
		h.session.toolUseCache = { tool: { name: "Bash", input: { command: "npm test" } } };
		h.dispatch({ type: "user", tool_use_result: { backgroundTaskId: "shell" }, message: { content: [
			{ type: "tool_result", tool_use_id: "tool", content: `Output is being written to: ${outputPath}.` },
		] } });
		h.dispatch({ subtype: "background_tasks_changed", tasks: [{ task_id: "shell", task_type: "local_bash" }] });
		expect(h.call("background_tasks").tasks[0].command).toBe("npm test");
		expect(await h.call("background_task_output", { taskId: "shell", path: "ignored" })).toEqual({ output: "first\nlast\n", truncated: false });
		await expect(h.call("background_task_output", { taskId: "unknown", path: outputPath })).rejects.toThrow("no output file");
	});

	it("acknowledges native stop acceptance without inventing task completion", async () => {
		const h = backgroundHarness();
		const stopTask = vi.fn().mockResolvedValue(undefined);
		h.session.query = { stopTask };
		h.dispatch({ subtype: "background_tasks_changed", tasks: [{ task_id: "shell", task_type: "local_bash" }] });
		await expect(h.call("stop_background_task", { taskId: "unknown" })).rejects.toThrow("not running");
		await expect(h.call("stop_background_task", { taskId: "shell" })).resolves.toEqual({});
		expect(stopTask).toHaveBeenCalledWith("shell");
		expect(h.call("background_tasks").tasks[0].state).toBe("running");
	});

	it("keeps an unacknowledged native stop retryable", async () => {
		vi.useFakeTimers();
		const h = backgroundHarness();
		h.session.query = { stopTask: vi.fn().mockRejectedValue(new Error("not accepted")) };
		h.dispatch({ subtype: "background_tasks_changed", tasks: [{ task_id: "shell", task_type: "local_bash" }] });
		const response = expect(h.call("stop_background_task", { taskId: "shell" })).rejects.toMatchObject({ data: { retryable: true } });
		await vi.advanceTimersByTimeAsync(1001);
		await response;
		expect(h.call("background_tasks").tasks[0].state).toBe("running");
	});
});

describe("Claude 0.93 hibernation admission", () => {
	it("preserves native settlement and waits for its notification followup", () => {
		const path = join(temporaryDirectory(), "hibernate.js");
		writeFileSync(path, `function settleLiveBackgroundTask(session, taskId) {
    const task = session.liveBackgroundTasks.get(taskId);
    if (!task) return;
    session.liveBackgroundTasks.delete(taskId);
    session.settled = taskId;
}
function update(session, message) { session.lastSessionState = message.state; }
function reconcile(session, message) { switch (message.subtype) { case "background_tasks_changed": break; } }
connection.onRequest(GOAL_CONTROL_METHOD, { parse: parseGoalRequest }, (ctx) => agent.goal(ctx.params));`);
		expect(patchClaudeHibernationCheck(path)).toBe(true);
		expect(patchClaudeHibernationCheck(path)).toBe(false);
		const handlers = new Map();
		const connection = { onRequest(method, _parser, handler) { handlers.set(method, handler); return connection; } };
		const session = { liveBackgroundTasks: new Map([["shell", {}]]), lastSessionState: "idle" };
		let now = 20000;
		const settle = new Function("connection", "agent", "GOAL_CONTROL_METHOD", "parseGoalRequest", "RequestError", "Date", `${readFileSync(path, "utf8")}\nreturn settleLiveBackgroundTask;`)(
			connection, { sessions: { native: session } }, "goal", p => p, { invalidParams: () => new Error("invalid") }, { now: () => now },
		);
		const check = () => handlers.get("_ao/session/can_hibernate")({ params: { sessionId: "native" } }).canHibernate;
		expect(check()).toBe(false);
		settle(session, "shell");
		expect(session.settled).toBe("shell");
		expect(check()).toBe(false);
		now += 10000;
		expect(check()).toBe(true);
		session.lastSessionState = "running";
		expect(check()).toBe(false);
	});

	it.skipIf(!nativeAdapterAvailable)("holds native level removals once and ignores repeated empty or foreground-only levels", async () => {
		const native = readFileSync(join(nativeRuntimeRoot, "dist/acp-agent.js"), "utf8");
		const settleStart = native.indexOf("function settleLiveBackgroundTask(session, taskId) {");
		const settleEnd = native.indexOf("\n}", settleStart) + 2;
		const levelStart = native.indexOf('case "background_tasks_changed":');
		const levelEnd = native.indexOf("\n                            default:", levelStart);
		expect(settleStart).toBeGreaterThanOrEqual(0);
		expect(levelEnd).toBeGreaterThan(levelStart);
		const settle = native.slice(settleStart, settleEnd)
			.replace("    session.aoTaskEndedAt = Date.now();\n", "")
			.replace("    session.aoHibernateBackgroundIds?.delete(taskId);\n", "");
		const level = native.slice(levelStart, levelEnd)
			.replace(/\s*aoObserveHibernationLevel\(session, message.tasks\);/, "");
		const path = join(temporaryDirectory(), "native-hibernate.js");
		writeFileSync(path, `${settle}
function update(session, message) { session.lastSessionState = message.state; }
async function dispatch(session, message) { switch (message.subtype) { ${level} } }
connection.onRequest(GOAL_CONTROL_METHOD, { parse: parseGoalRequest }, (ctx) => agent.goal(ctx.params));`);
		patchClaudeHibernationCheck(path);
		const handlers = new Map();
		const connection = { onRequest(method, _parser, handler) { handlers.set(method, handler); return connection; } };
		const session = { liveBackgroundTasks: new Map(), lastSessionState: "idle" };
		let now = 20000;
		const api = new Function("connection", "agent", "GOAL_CONTROL_METHOD", "parseGoalRequest", "RequestError", "Date", "asyncTasks", "aoObserveBackgroundTasks", "MAX_RESUMABLE_SUBAGENTS", `${readFileSync(path, "utf8")}\nreturn { dispatch, settleLiveBackgroundTask };`)(
			connection, { sessions: { native: session } }, "goal", p => p, { invalidParams: () => new Error("invalid") }, { now: () => now }, { backgroundTasksChanged: async () => {} }, () => {}, 256,
		);
		const check = () => handlers.get("_ao/session/can_hibernate")({ params: { sessionId: "native" } }).canHibernate;
		const reconcile = tasks => api.dispatch(session, { subtype: "background_tasks_changed", tasks });
		for (const isSubagent of [false, true]) {
			session.liveBackgroundTasks = new Map([["task", { isSubagent }]]);
			await reconcile([{ task_id: "task" }]);
			expect(check()).toBe(false);
			await reconcile([]);
			expect(check()).toBe(false);
			const endedAt = session.aoTaskEndedAt;
			now += 5000;
			await reconcile([]);
			expect(session.aoTaskEndedAt).toBe(endedAt);
			now += 5000;
			expect(check()).toBe(true);
		}
		session.liveBackgroundTasks = new Map([["foreground", { isSubagent: true }]]);
		const endedAt = session.aoTaskEndedAt;
		await reconcile([]);
		expect(session.aoTaskEndedAt).toBe(endedAt);
		expect(check()).toBe(true);
		await reconcile([{ task_id: "level-only" }]);
		expect(check()).toBe(false);
		await reconcile([]);
		expect(check()).toBe(false);
		now += 10000;
		expect(check()).toBe(true);
		session.liveBackgroundTasks.set("edge", { isSubagent: false });
		await reconcile([{ task_id: "edge" }]);
		api.settleLiveBackgroundTask(session, "edge");
		const edgeEndedAt = session.aoTaskEndedAt;
		now += 5000;
		await reconcile([]);
		expect(session.aoTaskEndedAt).toBe(edgeEndedAt);
		now += 5000;
		expect(check()).toBe(true);
	});
});

function contextHarness() {
	const path = join(temporaryDirectory(), "context.js");
	writeFileSync(path, `function result(session, sendUpdate) {
                            let lastAssistantUsage = {};
                            let lastAssistantTotalUsage = 12;
                            const params = { sessionId: "native" };
                            const attachUsageModel = update => ({ ...update, _meta: { "_claude/model": "model" } });
                            // Send usage_update notification
                            sendUpdate({ update: attachUsageModel({ used: lastAssistantTotalUsage }) });
                            // A model cycle that Claude Code started on its own ends at its result.
                            return () => { lastAssistantUsage = {}; };
}`);
	expect(patchClaudeContextUsage(path)).toBe(true);
	expect(patchClaudeContextUsage(path)).toBe(false);
	const result = new Function(`${readFileSync(path, "utf8")}\nreturn result;`)();
	return result;
}

describe("retained context snapshot", () => {
	it("leaves the result immediate and publishes the later SDK snapshot", async () => {
		let resolve;
		const usage = new Promise(done => { resolve = done; });
		const session = { models: { currentModelId: "model" }, query: { getContextUsage: () => usage } };
		const updates = [];
		contextHarness().call({ logger: { error: vi.fn() } }, session, value => updates.push(value));
		expect(updates).toHaveLength(1);
		resolve({ totalTokens: 22, rawMaxTokens: 1000 });
		await vi.waitFor(() => expect(updates).toHaveLength(2));
		expect(updates[1].update).toMatchObject({ sessionUpdate: "usage_update", used: 22, size: 1000, _meta: { "_claude/model": "model" } });
		expect(session.contextUsedTokens).toBe(22);
	});

	it("discards a late snapshot after another assistant message", async () => {
		let resolve;
		const usage = new Promise(done => { resolve = done; });
		const session = { models: { currentModelId: "model" }, query: { getContextUsage: () => usage } };
		const updates = [];
		const advance = contextHarness().call({ logger: { error: vi.fn() } }, session, value => updates.push(value));
		advance();
		resolve({ totalTokens: 22, rawMaxTokens: 1000 });
		await new Promise(done => setImmediate(done));
		expect(updates).toHaveLength(1);
	});
});

describe("native compaction publication", () => {
	it("maps the native compaction wire contract without forwarding duplicate tool calls", async () => {
		const path = join(temporaryDirectory(), "compaction-wire.js");
		writeFileSync(path, `const compaction = new ContextCompactionLifecycle((notification) => sendUpdate(notification), {});`);
		patchClaudeCompactionStatus(path);
		const updates = [];
		let notify;
		new Function("ContextCompactionLifecycle", "sendUpdate", readFileSync(path, "utf8"))(
			class { constructor(publish) { notify = publish; } }, notification => updates.push(notification),
		);
		await notify({ sessionId: "native", update: { sessionUpdate: "tool_call", status: "in_progress" } });
		await notify({ sessionId: "native", update: { sessionUpdate: "tool_call_update", rawOutput: { preTokens: 900, postTokens: 300 } } });
		await notify({ sessionId: "native", update: { sessionUpdate: "compaction_update", status: "failed", error: "refused" } });
		expect(updates.map(value => value.update._meta["ao/compaction"])).toEqual([
			{ status: "started" }, { status: "completed", tokensBefore: 900, tokensAfter: 300 }, { status: "failed", error: { message: "refused" } },
		]);
		expect(updates.every(value => value.update.sessionUpdate === "session_info_update")).toBe(true);
	});

	for (const airClient of [false, true]) {
	it.skipIf(!nativeAdapterAvailable)(`bridges the actual 0.93 lifecycle with airClient=${airClient} without duplicate tool calls`, async () => {
		const { ContextCompactionLifecycle } = await import(pathToFileURL(join(nativeRuntimeRoot, "dist/context-compaction.js")).href);
		const { ClientCapabilities } = await import(pathToFileURL(join(nativeRuntimeRoot, "dist/tool-calls/client-capabilities.js")).href);
		const capabilities = airClient ? { _meta: { jetbrains: { air: { version: 1, capabilities: ["sessionFailure"] } } } } : {};
		expect(ClientCapabilities.from(capabilities).air.client).toBe(airClient);
		const path = join(temporaryDirectory(), "compaction.js");
		writeFileSync(path, `function create(sendUpdate) {
const compaction = new ContextCompactionLifecycle((notification) => sendUpdate(notification), {
sessionId: "native", presentation: "tool_call", airClient: ${airClient}
});
return compaction;
}`);
		expect(patchClaudeCompactionStatus(path)).toBe(true);
		expect(patchClaudeCompactionStatus(path)).toBe(false);
		const create = new Function("ContextCompactionLifecycle", `${readFileSync(path, "utf8")}\nreturn create;`)(ContextCompactionLifecycle);
		const updates = [];
		const compact = create(async notification => { updates.push(notification); });
		await compact.start("one");
		await compact.finish("one", "completed");
		await compact.finish("one", "completed", { preTokens: 900, postTokens: 300 }, true);
		expect(updates.map(value => value.update.sessionUpdate)).toEqual(["session_info_update", "session_info_update", "session_info_update"]);
		expect(updates.map(value => value.update._meta["ao/compaction"].status)).toEqual(["started", "completed", "completed"]);
		expect(updates[2].update._meta["ao/compaction"]).toEqual({ status: "completed", tokensBefore: 900, tokensAfter: 300 });
		if (airClient) expect(updates[2].update._meta.jetbrains.air.contextCompaction).toMatchObject({ preTokens: 900, postTokens: 300 });
		await compact.reset();
		await compact.start("two");
		await compact.finish("two", "failed", { error: "provider refused" });
		expect(updates.at(-1).update._meta["ao/compaction"]).toEqual({ status: "failed", error: { message: "provider refused" } });
		expect(updates).toHaveLength(5);
	});
	}
});

describe("pinned 0.93 runtime integration", () => {
	it.skipIf(!nativeAdapterAvailable)("applies only AO extensions to the actual adapter and leaves valid JavaScript", () => {
		expect(JSON.parse(readFileSync(join(nativeRuntimeRoot, "package.json"), "utf8")).version).toBe("0.93.0");
		const path = join(temporaryDirectory(), "acp-agent.mjs");
		const original = readFileSync(join(nativeRuntimeRoot, "dist/acp-agent.js"), "utf8");
		writeFileSync(path, original);
		for (const patch of [patchClaudeRetryDetails, patchClaudeBackgroundTasks, patchClaudeHibernationCheck, patchClaudeContextUsage, patchClaudeCompactionStatus]) {
			patch(path);
			const once = readFileSync(path, "utf8");
			expect(patch(path)).toBe(false);
			expect(readFileSync(path, "utf8")).toBe(once);
		}
		expect(() => execFileSync(process.execPath, ["--check", path], { windowsHide: true })).not.toThrow();
		const patched = readFileSync(path, "utf8");
		expect(patched).toContain("const isAutonomousResult = startedByClaudeCode && !answersPendingPrompt(message);");
		expect(patched).toContain("dropping ${session.owedTrailingIdles} unpaid trailing-idle debt");
		expect(patched).toContain("function isSteeredSettleReady(turn)");
		expect(patched).toContain("refreshContextWindowInBackground(sessionId, session)");
	});
});

describe("createWorkDirectory", () => {
	it("places extraction on the output filesystem", () => {
		const outputRoot = temporaryDirectory();
		const workDirectory = createWorkDirectory(outputRoot);

		expect(dirname(workDirectory)).toBe(outputRoot);
		expect(existsSync(workDirectory)).toBe(true);
	});
});

describe("runtimeSourceFiles", () => {
	it("packages and fingerprints the ACP runtime manifest", () => {
		expect(runtimeSourceFiles()).toEqual(["package.json", "package-lock.json"]);
	});
});

describe("npmInvocation", () => {
	it("runs the parent npm CLI through Node on Windows", () => {
		expect(
			npmInvocation(["ci", "--omit=dev"], {
				platform: "win32",
				execPath: "C:\\node\\node.exe",
				npmExecPath: "C:\\node\\node_modules\\npm\\bin\\npm-cli.js",
				commandInterpreter: "C:\\Windows\\System32\\cmd.exe",
			}),
		).toEqual({
			command: "C:\\node\\node.exe",
			args: ["C:\\node\\node_modules\\npm\\bin\\npm-cli.js", "ci", "--omit=dev"],
		});
	});

	it("falls back to cmd.exe for a directly invoked Windows build script", () => {
		expect(
			npmInvocation(["ci"], {
				platform: "win32",
				npmExecPath: null,
				commandInterpreter: "C:\\Windows\\System32\\cmd.exe",
			}),
		).toEqual({
			command: "C:\\Windows\\System32\\cmd.exe",
			args: ["/d", "/s", "/c", "npm.cmd", "ci"],
		});
	});

	it("invokes npm directly on Unix when no parent npm CLI is available", () => {
		expect(npmInvocation(["ci"], { platform: "linux", npmExecPath: null })).toEqual({
			command: "npm",
			args: ["ci"],
		});
	});
});

describe("patchClaudeRetryDetails", () => {
	it("keeps Claude's retry delay in the published session failure", () => {
		const adapterPath = join(temporaryDirectory(), "acp-agent.js");
		writeFileSync(
			adapterPath,
			`
                            case "api_retry": {
                                const kind = message.error_status === null
                                    ? "transport_lost"
                                    : providerFailureCategory(message.error);
                                const seconds = (ms) => \`${"${Math.max(1, Math.round(ms / 1000))}s"}\`;
                                const noResponse = message.no_response
                                    ? \` No response after ${"${seconds(message.no_response.waited_ms)}"}; waiting up to ${"${seconds(message.no_response.retry_wait_ms)}"}.\`
                                    : "";
                                const title = message.error_status === null
                                    ? \`Reconnecting to Claude, attempt ${"${message.attempt}"} of ${"${message.max_retries}"}.${"${noResponse}"}\`
                                    : \`Retrying Claude, attempt ${"${message.attempt}"} of ${"${message.max_retries}"}.${"${noResponse}"}\`;
                                await publishSessionFailure(kind, { title, severity: "warning" });
                                break;
                            }
                            case "model_refusal_fallback": {
`,
		);

		expect(patchClaudeRetryDetails(adapterPath)).toBe(true);
		expect(patchClaudeRetryDetails(adapterPath)).toBe(false);
		const patched = readFileSync(adapterPath, "utf8");
		expect(patched).toContain("message.retry_delay_ms / 1000");
		expect(patched).toContain("Trying again in ${retryDelay}.");
		expect(patched).toContain("details: retryDetails");
	});

	it("fails packaging if the pinned retry block changes", () => {
		const adapterPath = join(temporaryDirectory(), "acp-agent.js");
		const changed = 'case "api_retry": { publishRetry(); } case "model_refusal_fallback": {';
		writeFileSync(adapterPath, changed);
		expect(() => patchClaudeRetryDetails(adapterPath)).toThrow("retry patch");
		expect(readFileSync(adapterPath, "utf8")).toBe(changed);
	});
});

describe("pruneNodeDistribution", () => {
	it.skipIf(process.platform === "win32")("removes Unix package-manager links before deleting their targets", () => {
		const nodeRoot = temporaryDirectory();
		const bin = join(nodeRoot, "bin");
		const npmBin = join(nodeRoot, "lib", "node_modules", "npm", "bin");
		mkdirSync(bin, { recursive: true });
		mkdirSync(npmBin, { recursive: true });
		writeFileSync(join(bin, "node"), "node");
		writeFileSync(join(npmBin, "npm-cli.js"), "npm");
		writeFileSync(join(npmBin, "npx-cli.js"), "npx");
		symlinkSync("../lib/node_modules/npm/bin/npm-cli.js", join(bin, "npm"));
		symlinkSync("../lib/node_modules/npm/bin/npx-cli.js", join(bin, "npx"));
		symlinkSync("../lib/node_modules/corepack/dist/corepack.js", join(bin, "corepack"));

		pruneNodeDistribution(nodeRoot);

		expect(readdirSync(bin)).toEqual(["node"]);
		expect(existsSync(join(nodeRoot, "lib"))).toBe(false);
	});

	it("removes package-manager files and modules from a Windows distribution", () => {
		const nodeRoot = temporaryDirectory();
		writeFileSync(join(nodeRoot, "node.exe"), "node");
		writeFileSync(join(nodeRoot, "LICENSE"), "license");
		for (const name of ["corepack", "corepack.cmd", "npm", "npm.cmd", "npx", "npx.cmd"]) {
			writeFileSync(join(nodeRoot, name), name);
		}
		mkdirSync(join(nodeRoot, "node_modules", "npm"), { recursive: true });

		pruneNodeDistribution(nodeRoot);

		expect(readdirSync(nodeRoot).sort()).toEqual(["LICENSE", "node.exe"]);
	});
});

function temporaryDirectory() {
	const directory = mkdtempSync(join(tmpdir(), "ao-acp-runtime-test-"));
	temporaryDirectories.push(directory);
	return directory;
}

describe("archiveExtraction", () => {
	// Extraction must not go through PowerShell's Expand-Archive: it is bound by
	// MAX_PATH, and with LongPathsEnabled=0 a deep checkout pushes Node's bundled
	// npm tree past 260 characters, where it fails while still exiting zero.
	it("uses bsdtar for the Windows zip", () => {
		expect(
			archiveExtraction("C:\\w\\node.zip", "C:\\w", {
				platform: "win32",
				systemRoot: "C:\\Windows",
			}),
		).toEqual({
			command: "C:\\Windows\\System32\\tar.exe",
			args: ["-xf", "C:\\w\\node.zip", "-C", "C:\\w"],
		});
	});

	it("keeps gzip handling on the other platforms", () => {
		for (const platform of ["darwin", "linux"]) {
			expect(archiveExtraction("/w/node.tar.gz", "/w", { platform })).toEqual({
				command: "tar",
				args: ["-xzf", "/w/node.tar.gz", "-C", "/w"],
			});
		}
	});

	it("never shells out to a command interpreter", () => {
		for (const platform of ["win32", "darwin", "linux"]) {
			const { command } = archiveExtraction("/w/a", "/w", {
				platform,
				systemRoot: "C:\\Windows",
			});
			expect(command).not.toMatch(/powershell|cmd\.exe|\bsh\b/i);
		}
	});
});
