import { mkdtempSync, readFileSync, rmSync, unlinkSync, writeFileSync } from "node:fs";
import { join, win32 } from "node:path";

const ROOT_BUILD_TOOLS = ["corepack", "corepack.cmd", "npm", "npm.cmd", "npx", "npx.cmd"];
const BIN_BUILD_TOOLS = ["corepack", "npm", "npx"];
const BUILD_ONLY_CONTENT = ["include", "lib", "node_modules", "share", "CHANGELOG.md", "README.md"];

export function runtimeSourceFiles() {
	return ["package.json", "package-lock.json"];
}

export function createWorkDirectory(outputRoot) {
	// Windows runners commonly keep the checkout on D: and the OS temp directory
	// on C:. Keep extraction beside its destination so the final rename remains
	// an atomic, same-filesystem operation on every platform.
	return mkdtempSync(join(outputRoot, ".node-download-"));
}

export function npmInvocation(
	args,
	{
		platform = process.platform,
		execPath = process.execPath,
		npmExecPath = process.env.npm_execpath,
		commandInterpreter = process.env.ComSpec,
	} = {},
) {
	// npm exposes the JavaScript entry point of the npm instance running this
	// package script. Invoking it with Node avoids the npm.cmd shell boundary on
	// Windows and keeps the nested install on the same npm version as the build.
	if (npmExecPath) {
		return { command: execPath, args: [npmExecPath, ...args] };
	}
	if (platform === "win32") {
		return {
			command: commandInterpreter || "cmd.exe",
			args: ["/d", "/s", "/c", "npm.cmd", ...args],
		};
	}
	return { command: "npm", args };
}

/**
 * Preserve Claude's API-retry backoff in the ACP session-failure extension.
 *
 * claude-agent-acp 0.93 reports retry count and no-response timing, but still
 * drops the SDK's general retry_delay_ms before the event reaches ACP clients.
 * The narrow block match is an upgrade tripwire: if the pinned adapter changes,
 * packaging fails instead of silently returning to an unobservable retry loop.
 */
export function patchClaudeRetryDetails(adapterPath) {
	const source = readFileSync(adapterPath, "utf8");
	const caseStart = source.indexOf('case "api_retry": {');
	const caseEnd = source.indexOf('case "model_refusal_fallback":', caseStart);
	if (caseStart < 0 || caseEnd < 0) {
		throw new Error("claude-agent-acp no longer contains the expected api_retry block");
	}

	let block = source.slice(caseStart, caseEnd);
	if (block.includes("const retryDetails =")) return false;

	const original = 'await publishSessionFailure(kind, { title, severity: "warning" });';
	if (block.indexOf(original) < 0 || block.indexOf(original) !== block.lastIndexOf(original)) {
		throw new Error("claude-agent-acp api_retry block no longer matches AO's retry patch");
	}

	const replacement = [
		"const retryDelay = message.retry_delay_ms >= 1000",
		"                                    ? `${Number((message.retry_delay_ms / 1000).toFixed(1))}s`",
		"                                    : `${message.retry_delay_ms}ms`;",
		'                                const retryDetails = `${message.error_status === null ? "Connection error." : `API error ${message.error_status}.`} Trying again in ${retryDelay}.`;',
		'                                await publishSessionFailure(kind, { title, severity: "warning", details: retryDetails });',
	].join("\n");
	block = block.replace(original, replacement);

	writeFileSync(adapterPath, source.slice(0, caseStart) + block + source.slice(caseEnd));
	return true;
}

// AO's complete background inventory is separate from the bridge's native
// registry, which also owns foreground calls used for permission attribution.
function aoObserveBackgroundTasks(session, message) {
	const now = Date.now();
	const live = session.aoBackgroundLive ??= new Map();
	const known = session.aoBackgroundKnown ??= new Map();
	const native = session.aoBackgroundNative ??= new Set();
	const recent = session.aoBackgroundRecent ??= new Map();
	for (const [id, task] of known) {
		if (!native.has(id) && now - task.observedAt > 30000) known.delete(id);
	}
	for (const [id, task] of recent) {
		if (now - Date.parse(task.endedAt) >= 30000) recent.delete(id);
	}
	if (message.subtype === "background_tasks_changed") {
		for (const id of native) {
			const record = known.get(id);
			if (record) record.observedAt = now;
		}
		native.clear();
		live.clear();
		for (const task of message.tasks) {
			const previous = known.get(task.task_id);
			const sameRun = !task.run_id || !previous?.runId || task.run_id === previous.runId;
			const record = {
				id: task.task_id, runId: task.run_id ?? (sameRun ? previous?.runId : undefined),
				kind: task.task_type === "local_bash" ? "shell" : task.task_type === "local_agent" ? "agent" : "other",
				description: task.description ?? "", state: "running", observedAt: now, wasBackground: true,
				ambient: task.ambient === true || (sameRun && previous?.ambient === true),
				startedAt: (sameRun && previous?.startedAt) || new Date(now).toISOString(),
			};
			native.add(record.id);
			known.set(record.id, record);
			if (!record.ambient) live.set(record.id, record);
			recent.delete(record.id);
		}
		session.aoBackgroundReady = true;
	} else if (message.subtype === "task_started") {
		let record = known.get(message.task_id);
		if (!record || (message.run_id && record.runId && message.run_id !== record.runId)) {
			record = { id: message.task_id, runId: message.run_id, observedAt: now, startedAt: new Date(now).toISOString() };
			known.set(message.task_id, record);
		}
		if (record && (!message.run_id || !record.runId || record.runId === message.run_id)) {
			record.ambient ||= message.ambient === true || message.skip_transcript === true;
			if (record.ambient) live.delete(record.id);
		}
	} else {
		const record = known.get(message.task_id);
		if (!record?.wasBackground || (message.run_id && record.runId && message.run_id !== record.runId)) return;
		if (message.subtype === "task_notification" && record.kind === "shell") aoNoteBackgroundOutputFile(session, record.id, message.output_file);
		const status = message.subtype === "task_notification" ? message.status : message.patch?.status;
		if (["completed", "failed", "killed", "stopped"].includes(status)) {
			live.delete(record.id);
			if (!record.ambient && !recent.has(record.id)) {
				recent.set(record.id, { ...record, state: status === "killed" ? "stopped" : status, endedAt: new Date(now).toISOString() });
			}
		}
	}
	for (const id of known.keys()) {
		if (known.size <= 512) break;
		if (!native.has(id)) known.delete(id);
	}
	while (recent.size > 128) recent.delete(recent.keys().next().value);
}

function aoObserveBackgroundLaunch(session, message) {
	if (message.type !== "user" || !Array.isArray(message.message?.content)) return;
	const results = message.message.content.filter(block => block?.type === "tool_result");
	const shellId = message.tool_use_result?.backgroundTaskId;
	const monitorId = message.tool_use_result?.taskId;
	let taskId;
	let launch;
	if (typeof shellId === "string" && shellId) {
		taskId = shellId;
		const fileName = `${taskId}.output`;
		for (const block of results) {
			const text = typeof block.content === "string" ? block.content
				: Array.isArray(block.content) ? block.content.map(part => typeof part?.text === "string" ? part.text : "").join("\n") : "";
			const outputPath = aoBackgroundOutputPath(text, fileName);
			if (!outputPath && results.length > 1) continue;
			if (outputPath) aoNoteBackgroundTaskDir(session, outputPath, fileName);
			const command = session.toolUseCache?.[block.tool_use_id]?.input?.command;
			launch = { command: typeof command === "string" ? command : undefined, outputPath };
			break;
		}
	} else if (typeof monitorId === "string" && monitorId) {
		const calls = results.map(block => session.toolUseCache?.[block.tool_use_id]).filter(call => call?.name === "Monitor");
		if (calls.length !== 1) return;
		const command = calls[0].input?.command;
		taskId = monitorId;
		launch = { command: typeof command === "string" ? command : undefined, monitor: true };
	}
	if (!launch) return;
	const launches = session.aoBackgroundLaunches ??= new Map();
	const outputPath = launch.outputPath ?? launches.get(taskId)?.outputPath;
	launches.delete(taskId);
	launches.set(taskId, { ...launch, outputPath });
	while (launches.size > 128) launches.delete(launches.keys().next().value);
}

function aoNoteBackgroundTaskDir(session, path, fileName) {
	if (typeof path !== "string" || !path.endsWith(fileName)) return false;
	const dir = path.slice(0, -fileName.length);
	if (!/[\\/]$/.test(dir)) return false;
	session.aoBackgroundTaskDir = dir;
	return true;
}

function aoNoteBackgroundOutputFile(session, taskId, path) {
	if (!aoNoteBackgroundTaskDir(session, path, `${taskId}.output`)) return;
	const launches = session.aoBackgroundLaunches ??= new Map();
	const launch = launches.get(taskId);
	if (launch) {
		launch.outputPath ??= path;
		return;
	}
	launches.set(taskId, { outputPath: path });
	while (launches.size > 128) launches.delete(launches.keys().next().value);
}

function aoBackgroundOutputFor(session, taskId) {
	const launch = typeof taskId === "string" ? session.aoBackgroundLaunches?.get(taskId) : undefined;
	if (!launch) return undefined;
	if (launch.outputPath) return launch.outputPath;
	if (launch.monitor && session.aoBackgroundTaskDir && /^[A-Za-z0-9_-]+$/.test(taskId)) return `${session.aoBackgroundTaskDir}${taskId}.output`;
	return undefined;
}

function aoBackgroundOutputPath(text, fileName) {
	const root = /^(?:\/|[A-Za-z]:[\\/]|\\\\)/;
	const endsAt = (line, from) => {
		for (let end = line.indexOf(fileName, from); end >= 0; end = line.indexOf(fileName, end + 1)) {
			if (end > 0 && (line[end - 1] === "/" || line[end - 1] === "\\")) return end + fileName.length;
		}
		return -1;
	};
	for (const line of text.split(/\r?\n/)) {
		const anchor = /written to:\s*/i.exec(line);
		if (anchor) {
			const start = anchor.index + anchor[0].length;
			const end = endsAt(line, start);
			const path = end < 0 ? "" : line.slice(start, end).replace(/^['"(]/, "");
			if (root.test(path)) return path;
			continue;
		}
		const end = endsAt(line, 0);
		if (end < 0) continue;
		const head = line.slice(0, end);
		const starts = [...head.matchAll(/(?:^|[\s'"(])(?=\/|[A-Za-z]:[\\/]|\\\\)/g)].map(m => m.index + m[0].length);
		for (const start of starts.reverse()) {
			const path = head.slice(start);
			if (root.test(path)) return path;
		}
	}
	return undefined;
}

async function aoReadBackgroundOutput(path, maxBytes) {
	const { lstat, open, realpath } = process.getBuiltinModule("node:fs/promises");
	const { constants } = process.getBuiltinModule("node:fs");
	const { basename, dirname, join } = process.getBuiltinModule("node:path");
	if (/^(?:\\\\|\/\/)/.test(path)) return null;
	let file;
	try {
		if (!(await lstat(path)).isFile()) return null;
		file = await open(path, constants.O_RDONLY | (constants.O_NOFOLLOW ?? 0) | (constants.O_NONBLOCK ?? 0));
	} catch {
		return null;
	}
	try {
		const stats = await file.stat();
		if (!stats.isFile()) return null;
		if (await realpath(path) !== join(await realpath(dirname(path)), basename(path))) return null;
		const start = Math.max(0, stats.size - maxBytes);
		const buffer = Buffer.alloc(stats.size - start);
		const { bytesRead } = await file.read(buffer, 0, buffer.length, start);
		let output = buffer.subarray(0, bytesRead).toString("utf8");
		if (start > 0) {
			const at = output.replace(/[\r\n]+$/, "").indexOf("\n");
			if (at >= 0) output = output.slice(at + 1);
		}
		return { output, truncated: start > 0 };
	} finally {
		await file.close();
	}
}

export function patchClaudeBackgroundTasks(adapterPath) {
	let source = readFileSync(adapterPath, "utf8");
	const method = '"_ao/session/background_tasks"';
	if (source.includes(method)) return false;
	const marker = ".onRequest(GOAL_CONTROL_METHOD, { parse: parseGoalRequest }, (ctx) => agent.goal(ctx.params))";
	const cases = ["task_started", "task_updated", "task_notification", "background_tasks_changed"];
	const messages = /case "user":\s*case "assistant": \{/g;
	if (!source.includes(marker) || cases.some(name => source.split(`case "${name}":`).length !== 2) || source.match(messages)?.length !== 1) {
		throw new Error("claude-agent-acp no longer matches AO's background-task projection");
	}
	source = source.replace(messages, match => `${match}\n                        aoObserveBackgroundLaunch(session, message);`);
	for (const name of cases) {
		source = source.replace(`case "${name}":`, `case "${name}":\n                                aoObserveBackgroundTasks(session, message);`);
	}
	const registration = `.onRequest(${method}, { parse: params => params }, (ctx) => {
            const id = ctx.params?.sessionId;
            const session = typeof id === "string" && Object.hasOwn(agent.sessions, id) ? agent.sessions[id] : undefined;
            if (!session || session.queryClosed) throw RequestError.invalidParams(undefined, "Live Claude session unavailable.");
            if (!session.aoBackgroundReady) throw RequestError.methodNotFound("Background task snapshot unavailable.");
            aoObserveBackgroundTasks(session, { subtype: "prune" });
            const tasks = [...session.aoBackgroundLive.values(), ...session.aoBackgroundRecent.values()];
            return { tasks: tasks.map(({ id, runId, kind, description, state, startedAt, endedAt }) => ({
                id, runId, kind, description, command: session.aoBackgroundLaunches?.get(id)?.command, state, startedAt, endedAt, stoppable: state === "running",
            })) };
        })
        .onRequest("_ao/session/background_task_output", { parse: params => params }, async (ctx) => {
            const id = ctx.params?.sessionId;
            const taskId = ctx.params?.taskId;
            const session = typeof id === "string" && Object.hasOwn(agent.sessions, id) ? agent.sessions[id] : undefined;
            if (!session || session.queryClosed) throw RequestError.invalidParams(undefined, "Live Claude session unavailable.");
            const path = aoBackgroundOutputFor(session, taskId);
            if (!path) throw RequestError.invalidParams(undefined, "This background task has no output file.");
            const maxBytes = Math.min(Math.max(Number(ctx.params?.maxBytes) || 65536, 1024), 1048576);
            const tail = await aoReadBackgroundOutput(path, maxBytes);
            if (!tail) throw RequestError.invalidParams(undefined, "This background task's output file is gone.");
            return tail;
        })
        .onRequest("_ao/session/stop_background_task", { parse: params => params }, async (ctx) => {
            const id = ctx.params?.sessionId;
            const taskId = ctx.params?.taskId;
            const session = typeof id === "string" && Object.hasOwn(agent.sessions, id) ? agent.sessions[id] : undefined;
            if (!session || session.queryClosed) throw RequestError.invalidParams(undefined, "Live Claude session unavailable.");
            if (typeof taskId !== "string" || !session.aoBackgroundLive?.has(taskId)) throw RequestError.invalidParams(undefined, "Background task is not running.");
            try {
                await session.query.stopTask(taskId);
            } catch (error) {
                const settleUntil = Date.now() + 1000;
                while (session.aoBackgroundLive?.has(taskId) && !session.queryClosed && Date.now() < settleUntil) {
                    await new Promise(resolve => setTimeout(resolve, Math.min(25, settleUntil - Date.now())));
                }
                if (!session.aoBackgroundLive?.has(taskId)) throw RequestError.invalidParams(undefined, "Background task is not running.");
                if (session.queryClosed) throw error;
                throw RequestError.internalError({ retryable: true }, "Stop not acknowledged; try again.");
            }
            return {};
        })
        `;
	const helpers = [
		aoObserveBackgroundTasks, aoObserveBackgroundLaunch, aoNoteBackgroundTaskDir, aoNoteBackgroundOutputFile,
		aoBackgroundOutputFor, aoBackgroundOutputPath, aoReadBackgroundOutput,
	].map(String).join("\n");
	writeFileSync(adapterPath, `${helpers}\n${source.replace(marker, registration + marker)}`);
	return true;
}

// Complete background levels also settle tasks when their final edge is lost.
// Only previously reported background ids count; excluding a foreground call
// from its first level must not start a notification-cycle grace period.
function aoObserveHibernationLevel(session, tasks) {
	const current = new Set(tasks.map(task => task.task_id));
	if (session.aoHibernateBackgroundIds &&
		[...session.aoHibernateBackgroundIds].some(id => !current.has(id))) {
		session.aoTaskEndedAt = Date.now();
	}
	session.aoHibernateBackgroundIds = current;
}

// 0.93 owns task settlement in a helper instead of direct task-id deletions.
// Keep that lifecycle intact and expose only AO's process-sleep admission RPC.
export function patchClaudeHibernationCheck(adapterPath) {
	let source = readFileSync(adapterPath, "utf8");
	const method = '"_ao/session/can_hibernate"';
	if (source.includes(method)) return false;
	const registration = ".onRequest(GOAL_CONTROL_METHOD, { parse: parseGoalRequest }, (ctx) => agent.goal(ctx.params))";
	const level = 'case "background_tasks_changed":';
	const ended = "    session.liveBackgroundTasks.delete(taskId);";
	const start = source.indexOf("function settleLiveBackgroundTask(session, taskId) {");
	const end = source.indexOf("\n}", start);
	if (!source.includes(registration) || source.split(level).length !== 2 || start < 0 || end < 0 ||
		!source.slice(start, end).includes(ended) || !source.includes("session.lastSessionState = message.state;")) {
		throw new Error("claude-agent-acp no longer matches AO's native-task hibernation check");
	}
	source = source.slice(0, start) + source.slice(start, end).replace(ended, `${ended}\n    session.aoTaskEndedAt = Date.now();\n    session.aoHibernateBackgroundIds?.delete(taskId);`) + source.slice(end);
	source = source.replace(level, `${level}\n                                aoObserveHibernationLevel(session, message.tasks);`);
	const handler = `.onRequest(${method}, { parse: params => params }, (ctx) => {
            const id = ctx.params?.sessionId;
            const session = typeof id === "string" && Object.hasOwn(agent.sessions, id) ? agent.sessions[id] : undefined;
            if (!session || session.queryClosed || !(session.liveBackgroundTasks instanceof Map)) {
                throw RequestError.invalidParams(undefined, "Live Claude session unavailable.");
            }
            const sdkIdle = session.lastSessionState === undefined || session.lastSessionState === "idle";
            const cyclePending = Date.now() - (session.aoTaskEndedAt ?? 0) < 10000;
            return { canHibernate: sdkIdle && !cyclePending && !(session.aoHibernateBackgroundIds?.size > 0) && !Array.from(session.liveBackgroundTasks.values()).some(task => !task.endedPerLevel) };
        })
        `;
	writeFileSync(adapterPath, `${String(aoObserveHibernationLevel)}\n${source.replace(registration, handler + registration)}`);
	return true;
}

// The native adapter supplies window discovery and turn settlement. This small
// extension only publishes the SDK's retained-context snapshot after a result.
export function patchClaudeContextUsage(adapterPath) {
	const source = readFileSync(adapterPath, "utf8");
	const marker = "// AO: refresh retained context without delaying the result.";
	if (source.includes(marker)) return false;
	const anchor = "                            // Send usage_update notification\n";
	const end = "                            // A model cycle that Claude Code started on its own ends at its";
	const startAt = source.indexOf(anchor);
	const endAt = source.indexOf(end, startAt);
	if (startAt < 0 || endAt < 0 || source.indexOf(anchor, startAt + 1) >= 0 ||
		!source.slice(startAt, endAt).includes("update: attachUsageModel({")) {
		throw new Error("claude-agent-acp result usage no longer matches AO's context patch");
	}
	const refresh = `                            ${marker}
                            if (lastAssistantTotalUsage !== null) {
                                const usageAtResult = lastAssistantUsage;
                                const modelAtResult = session.models.currentModelId;
                                void (async () => {
                                    let timer;
                                    try {
                                        const usage = await Promise.race([
                                            session.query.getContextUsage({ detail: "summary" }),
                                            new Promise((_, reject) => { timer = setTimeout(() => reject(new Error("Claude context usage timed out")), 2000); }),
                                        ]);
                                        if (lastAssistantUsage !== usageAtResult || session.models.currentModelId !== modelAtResult ||
                                            !Number.isFinite(usage.totalTokens) || usage.totalTokens <= 0 ||
                                            !Number.isFinite(usage.rawMaxTokens) || usage.rawMaxTokens <= 0) return;
                                        lastAssistantTotalUsage = usage.totalTokens;
                                        session.contextUsedTokens = usage.totalTokens;
                                        session.contextWindowSize = usage.rawMaxTokens;
                                        session.contextWindowAuthoritative = true;
                                        await sendUpdate({ sessionId: params.sessionId, update: attachUsageModel({
                                            sessionUpdate: "usage_update", used: usage.totalTokens, size: usage.rawMaxTokens,
                                        }) });
                                    } catch (error) {
                                        this.logger.error("Failed to refresh Claude context usage:", error);
                                    } finally {
                                        clearTimeout(timer);
                                    }
                                })();
                            }
`;
	writeFileSync(adapterPath, source.slice(0, endAt) + refresh + source.slice(endAt));
	return true;
}

// Translate the native 0.93 lifecycle at its publication boundary. Do not patch
// SDK status handling or reintroduce the obsolete 0.70 compaction text banners.
function aoPublishCompaction(notification, publish) {
	const update = notification.update;
	if (!["tool_call", "tool_call_update", "compaction_update"].includes(update.sessionUpdate)) return publish(notification);
	// AO opts into AIR metadata during initialize, so 0.93 puts compaction
	// figures and failures here and deliberately omits their rawOutput copy.
	const facts = update._meta?.jetbrains?.air?.contextCompaction ?? update.rawOutput ?? {};
	const status = update.status === "in_progress" ? "started" : update.status ?? "completed";
	const error = update.error ?? facts.error;
	return publish({
		sessionId: notification.sessionId,
		update: {
			sessionUpdate: "session_info_update",
			_meta: { ...update._meta, "ao/compaction": {
				status,
				...(Number.isFinite(facts.preTokens) ? { tokensBefore: facts.preTokens } : {}),
				...(Number.isFinite(facts.postTokens) ? { tokensAfter: facts.postTokens } : {}),
				...(typeof error === "string" && error ? { error: { message: error } } : {}),
			} },
		},
	});
}

export function patchClaudeCompactionStatus(adapterPath) {
	const source = readFileSync(adapterPath, "utf8");
	if (source.includes("function aoPublishCompaction(")) return false;
	const original = "const compaction = new ContextCompactionLifecycle((notification) => sendUpdate(notification), {";
	if (!source.includes(original) || source.indexOf(original) !== source.lastIndexOf(original)) {
		throw new Error("claude-agent-acp native compaction no longer matches AO's publication bridge");
	}
	const replacement = "const compaction = new ContextCompactionLifecycle((notification) => aoPublishCompaction(notification, sendUpdate), {";
	writeFileSync(adapterPath, `${String(aoPublishCompaction)}\n${source.replace(original, replacement)}`);
	return true;
}

export function pruneNodeDistribution(nodeRoot) {
	// The Unix archives expose npm/corepack as bin/ symlinks into lib/. Remove
	// the entry points before their targets so packagers never see dangling
	// links. Windows keeps the launchers at the archive root instead.
	for (const name of BIN_BUILD_TOOLS) {
		removeFile(join(nodeRoot, "bin", name));
	}
	for (const name of ROOT_BUILD_TOOLS) {
		removeFile(join(nodeRoot, name));
	}
	for (const name of BUILD_ONLY_CONTENT) {
		rmSync(join(nodeRoot, name), { recursive: true, force: true });
	}
}

function removeFile(path) {
	try {
		// unlink removes a symlink itself even when its target is already absent.
		unlinkSync(path);
	} catch (error) {
		if (error?.code !== "ENOENT") throw error;
	}
}

export function archiveExtraction(
	archivePath,
	workDir,
	{ platform = process.platform, systemRoot = process.env.SystemRoot } = {},
) {
	// Windows ships bsdtar as System32\tar.exe and it reads zip. PowerShell's
	// Expand-Archive is the obvious alternative but is bound by MAX_PATH: with
	// LongPathsEnabled=0 and a deep checkout, Node's bundled npm tree exceeds
	// 260 characters and extraction fails without a non-zero exit, so the build
	// only discovers it later, as a missing directory. bsdtar handles the same
	// archive at the same depth.
	if (platform === "win32") {
		if (!systemRoot) throw new Error("SystemRoot is required for Windows archive extraction");
		// Git Bash can put GNU tar ahead of System32 on PATH.
		return {
			command: win32.join(systemRoot, "System32", "tar.exe"),
			args: ["-xf", archivePath, "-C", workDir],
		};
	}
	return { command: "tar", args: ["-xzf", archivePath, "-C", workDir] };
}
