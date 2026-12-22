/**
 * Runs Pi's file and shell tools inside the thread's srv-openbot VM.
 *
 * OpenBot describes the thread in OPENBOT_SANDBOX_* variables. The manager behind OPENBOT_SANDBOX_SOCKET decides
 * whether the thread uses the host (`local`, stock tools) or a VM (`vm`). Every doubt is an error, never a host run.
 */

import { spawn } from "node:child_process";
import { randomUUID } from "node:crypto";
import { createReadStream, mkdtempSync, realpathSync, rmSync } from "node:fs";
import { readFile, realpath, rm, stat, writeFile } from "node:fs/promises";
import { request } from "node:http";
import { homedir, tmpdir } from "node:os";
import { dirname, isAbsolute, join, posix } from "node:path";
import { StringDecoder } from "node:string_decoder";
import { fileURLToPath } from "node:url";
import {
	type AgentToolResult,
	type AgentToolUpdateCallback,
	type BashOperations,
	createBashToolDefinition,
	createEditToolDefinition,
	createFindToolDefinition,
	createGrepToolDefinition,
	createLsToolDefinition,
	createReadToolDefinition,
	createWriteToolDefinition,
	DEFAULT_MAX_BYTES,
	detectSupportedImageMimeTypeFromFile,
	type ExtensionAPI,
	type ExtensionToolContext,
	formatSize,
	type GrepToolDetails,
	type GrepToolInput,
	type ToolDefinition,
	truncateHead,
	truncateLine,
} from "@earendil-works/pi-coding-agent";
import { type Static, type TSchema, Type } from "typebox";

const PREFIX = "OPENBOT_SANDBOX_";
const ENSURE_TIMEOUT_MS = 310_000;
const API_TIMEOUT_MS = 10_000;
const LEASE_TTL_SECONDS = 120;
const LEASE_RENEW_MS = 30_000;
const SHUTDOWN_TIMEOUT_MS = 3_000;
/** Quiet time after the remote command ended before a background process that holds its output is let go. */
const OUTPUT_GRACE_MS = 500;
/** How long a stopped command may take to confirm that its process group is gone. */
const STOP_GRACE_MS = 2_000;
const MAX_TIMEOUT_SECONDS = 2_147_483.647;
/** Bytes that Pi's image detection looks at. */
const IMAGE_SNIFF_BYTES = 4100;
/** Pi's limit for one line of grep output. */
const GREP_LINE_LENGTH = 500;

interface Config {
	socket: string;
	thread: { serverId: string; agentId: string; threadId: string; main: boolean };
	readRoots: string[];
}

interface Box {
	id: string;
	sshTarget: string;
	workspace: string;
	previewHost: string;
}

/** A sandbox and the SSH connection that one lease period uses. */
interface Link extends Box {
	directory: string;
	control: string;
	/** The connection failed, so the VM may be gone: the next call asks the manager again. */
	broken: boolean;
}

interface Session {
	ready: Promise<Link | null>;
	failure: Error | undefined;
	stale: () => boolean;
	close: () => void;
}

type Settings = ReturnType<ExtensionAPI["getSettings"]>;

class ApiError extends Error {
	readonly status: number;
	constructor(status: number, message: string) {
		super(message);
		this.status = status;
	}
}

const isRecord = (value: unknown): value is Record<string, unknown> =>
	typeof value === "object" && value !== null && !Array.isArray(value);
const messageOf = (error: unknown): string => (error instanceof Error ? error.message : String(error));
const inside = (parent: string, path: string): boolean => path === parent || path.startsWith(`${parent}/`);
const quote = (text: string): string => `'${text.replaceAll("'", `'\\''`)}'`;

function readConfig(env: NodeJS.ProcessEnv): Config {
	const get = (name: string): string => {
		const value = env[PREFIX + name];
		if (!value) throw new Error(`${PREFIX}${name} is not set`);
		return value;
	};
	const socket = get("SOCKET");
	if (!isAbsolute(socket)) throw new Error(`${PREFIX}SOCKET is not an absolute path`);
	const main = get("MAIN");
	if (main !== "0" && main !== "1") throw new Error(`${PREFIX}MAIN is neither 0 nor 1`);
	let readRoots: unknown;
	try {
		readRoots = JSON.parse(get("LOCAL_READ_ROOTS"));
	} catch (error) {
		throw new Error(`${PREFIX}LOCAL_READ_ROOTS: ${messageOf(error)}`);
	}
	if (!Array.isArray(readRoots) || !readRoots.every((root) => typeof root === "string" && isAbsolute(root)))
		throw new Error(`${PREFIX}LOCAL_READ_ROOTS is not a JSON array of absolute paths`);
	return {
		socket,
		thread: {
			serverId: get("SERVER_ID"),
			agentId: get("AGENT_ID"),
			threadId: get("THREAD_ID"),
			main: main === "1",
		},
		readRoots,
	};
}

function parseAnswer(answer: unknown): Box | null {
	if (isRecord(answer) && answer.mode === "local") return null;
	const box = isRecord(answer) && answer.mode === "vm" ? answer.sandbox : undefined;
	if (!isRecord(box)) throw new Error("srv-openbot gave a malformed answer");
	const { id, sshTarget, workspace, previewHost, state } = box;
	if (
		typeof id !== "string" ||
		!id ||
		typeof sshTarget !== "string" ||
		!/^root@[A-Za-z0-9][A-Za-z0-9._:-]*$/.test(sshTarget) ||
		typeof workspace !== "string" ||
		!/^\/[^\0]*[^/\0]$/.test(workspace) ||
		posix.normalize(workspace) !== workspace ||
		typeof previewHost !== "string" ||
		!/^[A-Za-z0-9][A-Za-z0-9._:-]*$/.test(previewHost)
	)
		throw new Error("srv-openbot gave a malformed sandbox");
	if (state !== "ready") throw new Error(`The sandbox is not ready: ${String(state)}`);
	return { id, sshTarget, workspace, previewHost };
}

async function callManager(
	socketPath: string,
	method: string,
	path: string,
	body: object | undefined,
	signal: AbortSignal,
): Promise<unknown> {
	const { promise, resolve, reject } = Promise.withResolvers<unknown>();
	const payload = body && JSON.stringify(body);
	const fail = (error: Error) =>
		reject(new Error(`srv-openbot is not available: ${messageOf(error.cause ?? error)}`, { cause: error }));
	const outgoing = request(
		{
			socketPath,
			method,
			path,
			signal,
			agent: false,
			headers: payload
				? { "content-type": "application/json", "content-length": Buffer.byteLength(payload) }
				: undefined,
		},
		(response) => {
			const chunks: Buffer[] = [];
			response.on("data", (chunk: Buffer) => chunks.push(chunk));
			response.on("error", fail);
			response.on("end", () => {
				const status = response.statusCode ?? 0;
				const text = Buffer.concat(chunks).toString("utf8");
				let value: unknown;
				try {
					value = text ? JSON.parse(text) : undefined;
				} catch {
					value = undefined;
				}
				if (status >= 200 && status < 300) return resolve(value);
				const reason = isRecord(value) && typeof value.error === "string" ? value.error : `HTTP ${status}`;
				reject(new ApiError(status, `srv-openbot: ${reason}`));
			});
		},
	);
	outgoing.on("error", fail);
	outgoing.end(payload);
	return promise;
}

/** Wait for `promise`, but let an abort go first. The work behind the promise continues for its other users. */
function abortable<T>(promise: Promise<T>, signal: AbortSignal | undefined): Promise<T> {
	if (!signal) return promise;
	const aborted = Promise.withResolvers<never>();
	const onAbort = () => aborted.reject(new Error("Operation aborted"));
	if (signal.aborted) onAbort();
	signal.addEventListener("abort", onAbort, { once: true });
	return Promise.race([aborted.promise, promise]).finally(() => signal.removeEventListener("abort", onAbort));
}

// ---------------------------------------------------------------------------------------------------------------------
// SSH
// ---------------------------------------------------------------------------------------------------------------------

/**
 * Runs the program that arrives on stdin, up to a NUL byte, in its own process group. Stdin then stays open: its end
 * means that the client stopped the command, lost the connection or died, and it kills the group. The exit code goes
 * to stderr, which the program cannot write to, so that 255 from the program differs from a failure of ssh.
 * Job control gives the program its own group and default signal handlers; it is off again before `wait`.
 */
const SUPERVISOR = `exec 3>&2 4<&0 2>/dev/null
IFS= read -r -d "" program <&4 || exit 1
cd -- "$1" || { printf "@openbot cwd\\n" >&3; exit 1; }
set -m
bash -c 'eval "exec </dev/null;$(cat)"' <<<"$program" 2>&1 3>&- 4<&- &
child=$!
set +m
{ while IFS= read -r _; do :; done; kill -KILL -- "-$child"; } <&4 >/dev/null 3>&- 4<&- &
watcher=$!
wait "$child"
code=$?
kill "$watcher"
printf "@openbot exit %d\\n" "$code" >&3`;

/**
 * Saves stdin to file $1. A file of $2 bytes at a temporary name next to it replaces it in one step, so a lost
 * connection never leaves half a file. The copy takes over mode and owner; links and devices are written through.
 */
const SAVE = `exec 3>&2 2>&1
save() {
  if [ -L "$file" ]; then
    file=$(readlink -f -- "$file" && printf x) || return
    file=\${file%??}
  fi
  if [ -d "$file" ]; then echo "EISDIR: illegal operation on a directory, open '$file'"; return 1; fi
  if [ -e "$file" ] && [ ! -f "$file" ]; then cat >"$file"; return; fi
  mkdir -p -- "\${file%/*}/" || return
  temporary=\${file%/*}/.openbot-$2
  if [ -f "$file" ]; then cp -p -- "$file" "$temporary" || return; fi
  cat >"$temporary" || return
  if [ "$(wc -c <"$temporary")" -ne "$1" ]; then echo "The transfer did not complete"; return 1; fi
  mv -f -- "$temporary" "$file"
}
file=$1 temporary=
save "$2" "$3"
code=$?
if [ -n "$temporary" ]; then rm -f -- "$temporary"; fi
printf "@openbot exit %d\\n" "$code" >&3`;

const STATUS = /^@openbot (?:exit (\d+)|(cwd))\n/m;

function sshArguments(link: Link): string[] {
	const options = [
		"BatchMode=yes",
		"StrictHostKeyChecking=accept-new",
		"UserKnownHostsFile=/dev/null",
		"LogLevel=ERROR",
		"ConnectTimeout=15",
		"ServerAliveInterval=15",
		"ServerAliveCountMax=4",
		"ControlMaster=auto",
		"ControlPersist=600",
		`ControlPath=${link.control}`,
	];
	// No user configuration: it could forward an agent into the VM or force a terminal.
	return ["-T", "-F", "/dev/null", ...options.flatMap((option) => ["-o", option])];
}

interface RemoteOptions {
	onData: (data: Buffer) => void;
	signal?: AbortSignal;
	/** Seconds. */
	timeout?: number;
}

const WORKING_DIRECTORY_MISSING = -1;

/** Run `command` in the guest and return its exit code. Rejects with `aborted`, `timeout:<seconds>` or ssh's failure. */
async function remote(
	link: Link,
	command: string,
	feed: (stdin: NodeJS.WritableStream) => void,
	{ onData, signal, timeout }: RemoteOptions,
): Promise<number> {
	if (signal?.aborted) throw new Error("aborted");
	const { promise, resolve, reject } = Promise.withResolvers<number>();
	const child = spawn("ssh", [...sshArguments(link), "--", link.sshTarget, command], { stdio: "pipe" });
	let log = "";
	let status: number | undefined;
	let stopped: Error | undefined;
	let settled = false;
	let grace: NodeJS.Timeout | undefined;
	let limit: NodeJS.Timeout | undefined;

	const finish = (failure?: Error) => {
		if (settled) return;
		settled = true;
		clearTimeout(grace);
		clearTimeout(limit);
		signal?.removeEventListener("abort", onAbort);
		child.stdin.destroy();
		child.stdout.destroy();
		child.stderr.destroy();
		child.kill();
		if (status === undefined) link.broken = true;
		if (stopped) return reject(stopped);
		if (status !== undefined) return resolve(status);
		const reason = failure?.message ?? (log.trim() || "the connection was lost");
		reject(new Error(`ssh to ${link.sshTarget} failed (exit ${child.exitCode ?? child.signalCode}): ${reason}`));
	};
	const finishAfter = (ms: number) => {
		clearTimeout(grace);
		grace = setTimeout(finish, ms);
	};
	const stop = (error: Error) => {
		if (stopped || settled) return;
		stopped = error;
		child.stdin.destroy();
		if (status === undefined) finishAfter(STOP_GRACE_MS);
	};
	const onAbort = () => stop(new Error("aborted"));

	signal?.addEventListener("abort", onAbort, { once: true });
	if (timeout !== undefined) limit = setTimeout(() => stop(new Error(`timeout:${timeout}`)), timeout * 1000);
	child.stdout.on("data", (data: Buffer) => {
		if (status !== undefined) finishAfter(OUTPUT_GRACE_MS);
		onData(data);
	});
	child.stderr.setEncoding("utf8").on("data", (text: string) => {
		if (status !== undefined) return;
		log += text;
		const match = STATUS.exec(log);
		if (!match) return;
		status = match[2] ? WORKING_DIRECTORY_MISSING : Number(match[1]);
		finishAfter(OUTPUT_GRACE_MS);
	});
	child.stdin.on("error", () => {});
	child.on("error", (error) => finish(error));
	child.on("exit", () => finishAfter(OUTPUT_GRACE_MS));
	child.on("close", () => finish());
	feed(child.stdin);
	return promise;
}

/** Open the shared connection. Parallel first commands would each open their own, and sshd drops some of those. */
async function dial(link: Link): Promise<void> {
	await remote(link, `printf "@openbot exit 0\\n" >&2`, (stdin) => stdin.end(), { onData: () => {} });
}

async function run(link: Link, cwd: string, program: string, options: RemoteOptions): Promise<number> {
	if (program.includes("\0")) throw new Error("The command contains a NUL byte");
	const command = `exec bash -c ${quote(SUPERVISOR)} bash ${quote(cwd)}`;
	const code = await remote(link, command, (stdin) => stdin.write(`${program}\0`), options);
	if (code === WORKING_DIRECTORY_MISSING)
		throw new Error(`Working directory does not exist: ${cwd}\nCannot execute bash commands.`);
	return code;
}

/** Run a short program for a file tool and collect its output. */
async function collect(
	link: Link,
	program: string,
	signal: AbortSignal | undefined,
): Promise<{ code: number; output: Buffer }> {
	const chunks: Buffer[] = [];
	const onData = (data: Buffer) => chunks.push(data);
	const code = await run(link, "/", program, { onData, signal }).catch((error) => {
		throw signal?.aborted ? new Error("Operation aborted") : error;
	});
	return { code, output: Buffer.concat(chunks) };
}

/** Shell text that runs `command` with its stdout as is, followed by a NUL byte and its stderr. */
const withErrors = (command: string): string =>
	`exec 5>&1; errors=$(${command} 2>&1 >&5 5>&-); code=$?; printf "\\0%s" "$errors"; exit "$code"`;

function fileError(code: string, reason: string, path: string): Error {
	return Object.assign(new Error(`${code}: ${reason}, open '${path}'`), { code });
}

async function readGuestFile(link: Link, path: string, signal: AbortSignal | undefined): Promise<Buffer> {
	const file = quote(path);
	const program = `[ -e ${file} ] || exit 66; [ ! -d ${file} ] || exit 67; exec cat -- ${file}`;
	const { code, output } = await collect(link, program, signal);
	if (code === 0) return output;
	if (code === 66) throw fileError("ENOENT", "no such file or directory", path);
	if (code === 67) throw fileError("EISDIR", "illegal operation on a directory", path);
	throw new Error(output.toString("utf8").trim() || `Could not read ${path} (exit ${code})`);
}

async function saveGuestFile(
	link: Link,
	path: string,
	size: number,
	feed: (stdin: NodeJS.WritableStream) => void,
	signal: AbortSignal | undefined,
): Promise<void> {
	const chunks: Buffer[] = [];
	const command = `exec bash -c ${quote(SAVE)} bash ${quote(path)} ${size} ${randomUUID()}`;
	const code = await remote(link, command, feed, { onData: (data) => chunks.push(data), signal }).catch((error) => {
		throw signal?.aborted ? new Error("Operation aborted") : error;
	});
	if (code !== 0) throw new Error(Buffer.concat(chunks).toString("utf8").trim() || `Could not write ${path}`);
}

function writeGuestFile(link: Link, path: string, content: string, signal: AbortSignal | undefined): Promise<void> {
	const data = Buffer.from(content, "utf8");
	return saveGuestFile(link, path, data.length, (stdin) => stdin.end(data), signal);
}

// ---------------------------------------------------------------------------------------------------------------------
// Paths
// ---------------------------------------------------------------------------------------------------------------------

/** The host's working directory, as Pi names it and as the file system does. */
function hostDirectories(cwd: string): string[] {
	try {
		const real = realpathSync(cwd);
		return real === cwd ? [cwd] : [cwd, real];
	} catch {
		return [cwd];
	}
}

function mapDirectory(link: Box, cwd: string, path: string): string {
	if (inside(link.workspace, path)) return path;
	const base = hostDirectories(cwd).find((directory) => inside(directory, path));
	return base === undefined ? path : link.workspace + path.slice(base.length);
}

/** The guest path for a tool's path argument, which Pi would resolve against the host. */
function guestPath(link: Box, cwd: string, input: string): string {
	let path = input.replace(/[\u00A0\u2000-\u200A\u202F\u205F\u3000]/g, " ").replace(/^@/, "");
	if (path.startsWith("file://")) path = fileURLToPath(path);
	if (path === "~" || path.startsWith("~/")) path = `/root${path.slice(1)}`;
	return mapDirectory(link, cwd, posix.resolve(link.workspace, path));
}

/** The real path of a host file that `read` may open, or undefined. */
async function readableHostFile(roots: string[], path: string): Promise<string | undefined> {
	const real = await realpath(path).catch(() => undefined);
	if (real === undefined) return undefined;
	for (const root of roots) {
		const realRoot = await realpath(root).catch(() => undefined);
		if (realRoot !== undefined && inside(realRoot, real)) return real;
	}
	return undefined;
}

// ---------------------------------------------------------------------------------------------------------------------
// Tools in the guest
// ---------------------------------------------------------------------------------------------------------------------

function guestShell(link: Link): BashOperations["exec"] {
	return (command, cwd, { onData, signal, timeout, env }) => {
		if (timeout !== undefined) {
			if (!Number.isFinite(timeout) || timeout <= 0)
				throw new Error("Invalid timeout: must be a finite number of seconds");
			if (timeout > MAX_TIMEOUT_SECONDS)
				throw new Error(`Invalid timeout: maximum is ${MAX_TIMEOUT_SECONDS} seconds`);
		}
		// Only Pi's session facts cross over; the host environment holds credentials.
		const exported = ["PI_SESSION_ID", "PI_PROVIDER", "PI_MODEL", "PI_REASONING_LEVEL"].flatMap((name) => {
			const value = env?.[name];
			return value === undefined ? [] : [`${name}=${quote(value)}`];
		});
		const program = exported.length > 0 ? `export ${exported.join(" ")};${command}` : command;
		return run(link, mapDirectory(link, cwd, cwd), program, { onData, signal, timeout }).then((exitCode) => ({
			exitCode,
		}));
	};
}

/** A line of `rg --json`. `begin` and `end` have no line number. */
interface RipgrepEvent {
	type: "begin" | "match" | "context" | "end" | "summary";
	data: { path?: { text?: string }; line_number: number; lines: { text?: string; bytes?: string } };
}

const FULL_OUTPUT = /Full output: ([^\n]+\/pi-bash-[0-9a-f]+\.log)\](?![\s\S]*Full output: )/;

/** Pi keeps the full text of truncated output on the host, where the model cannot read it. Copy it to the guest. */
async function moveFullOutput(link: Link, text: string, signal: AbortSignal | undefined): Promise<string> {
	const source = FULL_OUTPUT.exec(text)?.[1];
	if (source === undefined || dirname(source) !== tmpdir()) return text;
	const target = `/tmp/${posix.basename(source)}`;
	const { size } = await stat(source);
	await saveGuestFile(link, target, size, (stdin) => createReadStream(source).pipe(stdin), signal);
	return text.replace(source, () => target);
}

/** Pi's grep always starts a local rg, so this repeats its result handling around the guest's rg. */
async function guestGrep(
	link: Link,
	input: GrepToolInput,
	searchPath: string,
	signal: AbortSignal | undefined,
): Promise<AgentToolResult<GrepToolDetails | undefined>> {
	const context = input.context && input.context > 0 ? input.context : 0;
	const limit = Math.max(1, input.limit ?? 100);
	const args = ["rg", "--json", "--line-number", "--color=never", "--hidden"];
	if (input.ignoreCase) args.push("--ignore-case");
	if (input.literal) args.push("--fixed-strings");
	if (input.glob) args.push("--glob", input.glob);
	if (context > 0) args.push("--context", String(context));
	args.push("--", input.pattern, searchPath);
	const path = quote(searchPath);
	const program = `if [ -d ${path} ]; then echo directory; elif [ -e ${path} ]; then echo file; else echo missing; exit; fi
${withErrors(args.map(quote).join(" "))}`;

	let kind: string | undefined;
	let errors: string | undefined;
	let matchCount = 0;
	const matches: Array<{ file: string; line: number }> = [];
	const files = new Map<string, Map<number, string>>();
	const enough = new AbortController();
	const accept = (line: string) => {
		if (kind === undefined) {
			kind = line;
			return;
		}
		if (errors !== undefined || line.startsWith("\0")) {
			errors = errors === undefined ? line.slice(1) : `${errors}\n${line}`;
			return;
		}
		if (enough.signal.aborted || !line) return;
		let event: RipgrepEvent;
		try {
			event = JSON.parse(line);
		} catch {
			return;
		}
		const { type, data } = event;
		const last = matches.at(-1);
		// The last match still needs the lines after it.
		const ended = type === "end" || (type !== "begin" && (!last || data.line_number > last.line + context));
		if (matchCount >= limit && ended) return enough.abort();
		if (type !== "match" && type !== "context") return;
		const file: string | undefined = data.path?.text;
		if (file !== undefined) {
			let lines = files.get(file);
			if (!lines) files.set(file, (lines = new Map()));
			lines.set(data.line_number, data.lines.text ?? Buffer.from(data.lines.bytes ?? "", "base64").toString("utf8"));
		}
		if (type === "match" && matchCount < limit) {
			matchCount++;
			if (file !== undefined) matches.push({ file, line: data.line_number });
			if (matchCount >= limit && context === 0) enough.abort();
		}
	};

	const decoder = new StringDecoder("utf8");
	let rest = "";
	const onData = (data: Buffer) => {
		const lines = (rest + decoder.write(data)).split("\n");
		rest = lines.pop() ?? "";
		for (const line of lines) accept(line);
	};
	const either = signal ? AbortSignal.any([signal, enough.signal]) : enough.signal;
	let code = 0;
	try {
		code = await run(link, "/", program, { onData, signal: either });
		accept(rest);
	} catch (error) {
		if (signal?.aborted) throw new Error("Operation aborted");
		if (!enough.signal.aborted) throw error;
	}
	if (kind === "missing") throw new Error(`Path not found: ${searchPath}`);
	if (!enough.signal.aborted && code !== 0 && code !== 1)
		throw new Error(errors?.trim() || `ripgrep exited with code ${code}`);
	if (matchCount === 0) return { content: [{ type: "text", text: "No matches found" }], details: undefined };

	let linesTruncated = false;
	const output: string[] = [];
	for (const { file, line } of matches) {
		const name = kind === "directory" ? posix.relative(searchPath, file) : posix.basename(file);
		const lines = files.get(file);
		for (let current = Math.max(1, line - context); current <= line + context; current++) {
			let text = lines?.get(current);
			if (text === undefined) {
				// Pi counts the empty text after a final newline as a line.
				if (current < line || !lines?.get(current - 1)?.endsWith("\n")) continue;
				text = "";
			}
			const shown = truncateLine(text.replace(/\r?\n$/, "").replaceAll("\r", ""), GREP_LINE_LENGTH);
			linesTruncated ||= shown.wasTruncated;
			output.push(current === line ? `${name}:${current}: ${shown.text}` : `${name}-${current}- ${shown.text}`);
		}
	}
	const truncation = truncateHead(output.join("\n"), { maxLines: Number.MAX_SAFE_INTEGER });
	const details: GrepToolDetails = {};
	const notices: string[] = [];
	if (matchCount >= limit) {
		notices.push(`${limit} matches limit reached. Use limit=${limit * 2} for more, or refine pattern`);
		details.matchLimitReached = limit;
	}
	if (truncation.truncated) {
		notices.push(`${formatSize(DEFAULT_MAX_BYTES)} limit reached`);
		details.truncation = truncation;
	}
	if (linesTruncated) {
		notices.push(`Some lines truncated to ${GREP_LINE_LENGTH} chars. Use read tool to see full lines`);
		details.linesTruncated = true;
	}
	const notice = notices.length > 0 ? `\n\n[${notices.join(". ")}]` : "";
	return {
		content: [{ type: "text", text: truncation.content + notice }],
		details: notices.length > 0 ? details : undefined,
	};
}

async function guestFind(
	link: Link,
	pattern: string,
	searchPath: string,
	limit: number,
	signal: AbortSignal | undefined,
): Promise<string[]> {
	const args = ["--max-results", String(limit)];
	let glob = pattern;
	if (pattern.includes("/")) {
		args.push("--full-path");
		if (!pattern.startsWith("/") && !pattern.startsWith("**/") && pattern !== "**") glob = `**/${pattern}`;
	}
	args.push("--", glob, searchPath);
	// Like Pi: outside a repository .gitignore files still count, inside one fd's own rules apply.
	const program = `directory=${quote(searchPath)} outside=--no-require-git
while :; do
  if [ -e "$directory/.git" ]; then outside=; break; fi
  if [ "$directory" = / ]; then break; fi
  directory=\${directory%/*}; directory=\${directory:-/}
done
${withErrors(`fd --glob --color=never --hidden $outside ${args.map(quote).join(" ")}`)}`;
	const { code, output } = await collect(link, program, signal);
	const text = output.toString("utf8");
	const end = text.lastIndexOf("\0");
	const paths = text.slice(0, end).split("\n").flatMap((line) => line.trim() || []);
	if (code !== 0 && paths.length === 0) throw new Error(text.slice(end + 1).trim() || `fd exited with code ${code}`);
	return paths;
}

/** Entry names with their type: `d` directory, `f` other, `x` broken link. */
type Listing = Map<string, string> | "missing" | "file";

/** All of a directory in one round trip: Pi asks for the type of every entry. */
async function listGuestDirectory(
	link: Link,
	path: string,
	signal: AbortSignal | undefined,
): Promise<Listing> {
	const directory = quote(path);
	const program = `[ -e ${directory} ] || exit 66; [ -d ${directory} ] || exit 67; cd -- ${directory} || exit
shopt -s dotglob nullglob
for entry in *; do
  if [ -d "$entry" ]; then type=d; elif [ -e "$entry" ]; then type=f; else type=x; fi
  printf "%s%s\\0" "$type" "$entry"
done`;
	const { code, output } = await collect(link, program, signal);
	if (code === 66) return "missing";
	if (code === 67) return "file";
	if (code !== 0) throw new Error(`Cannot read directory: ${output.toString("utf8").trim()}`);
	const entries = output.toString("utf8").split("\0").slice(0, -1);
	return new Map(entries.map((entry) => [entry.slice(1), entry.charAt(0)]));
}

type GuestTool<P extends TSchema, D> = (
	link: Link,
	id: string,
	params: Static<P>,
	signal: AbortSignal | undefined,
	onUpdate: AgentToolUpdateCallback<D> | undefined,
	ctx: ExtensionToolContext,
) => Promise<AgentToolResult<D>>;

// ---------------------------------------------------------------------------------------------------------------------
// Extension
// ---------------------------------------------------------------------------------------------------------------------

export default function (pi: ExtensionAPI) {
	if (!Object.keys(process.env).some((name) => name.startsWith(PREFIX))) return;
	let config: Config | undefined;
	let configError = "";
	try {
		config = readConfig(process.env);
	} catch (error) {
		configError = `The sandbox configuration is incomplete: ${messageOf(error)}`;
	}
	const readRoots = config?.readRoots ?? [];

	/** The manager's decision. It stays for the life of the process. */
	let mode: "local" | "vm" | undefined;
	let inFlight: Promise<Box | null> | undefined;
	/** The lease period: open while a turn or a tool call runs. */
	let current: Session | undefined;
	/** The sandbox of the latest good answer, for the prompt. */
	let known: Box | undefined;
	/** The latest lease period, also when it failed. */
	let latest: Session | undefined;
	let holders = 0;
	let inTurn = false;
	let directory: string | undefined;
	let connections = 0;
	const closing = new Set<Promise<unknown>>();
	const shutdown = new AbortController();

	const manager = (method: string, path: string, body?: object, signal = AbortSignal.timeout(API_TIMEOUT_MS)) => {
		if (!config) return Promise.reject(new Error(configError));
		return callManager(config.socket, method, path, body, signal);
	};
	const leasePath = (box: Box, lease: string) => `/v1/sandboxes/${encodeURIComponent(box.id)}/leases/${lease}`;

	const ensure = (): Promise<Box | null> => {
		inFlight ??= (async () => {
			const signal = AbortSignal.any([shutdown.signal, AbortSignal.timeout(ENSURE_TIMEOUT_MS)]);
			const box = parseAnswer(await manager("POST", "/v1/sandboxes/ensure", config?.thread, signal));
			if (box === null && mode === "vm")
				throw new Error("This thread runs in a VM, but srv-openbot now says local. Restart the thread to use the host");
			if (mode === undefined) {
				mode = box === null ? "local" : "vm";
				if (box !== null && !shutdown.signal.aborted) registerKeepalive();
			}
			return box;
		})().finally(() => {
			inFlight = undefined;
		});
		return inFlight;
	};

	const isGone = (error: unknown) => error instanceof ApiError && (error.status === 404 || error.status === 409);

	const openSession = (): Session => {
		const lease = `turn-${randomUUID()}`;
		let link: Link | undefined;
		let renewal: NodeJS.Timeout | undefined;
		let closed = false;
		let gone = false;
		const connect = async (retry: boolean): Promise<Link | null> => {
			const box = await ensure();
			if (box === null) return null;
			known = box;
			try {
				await manager("PUT", leasePath(box, lease), { ttlSeconds: LEASE_TTL_SECONDS });
			} catch (error) {
				// The VM stopped between the two requests.
				if (retry && isGone(error)) return connect(false);
				throw error;
			}
			// Not tmpdir(): macOS allows 104 bytes for a socket path. mkdtemp makes the directory private.
			directory ??= mkdtempSync("/tmp/openbot-ssh-");
			link = { ...box, directory, control: join(directory, String(connections++)), broken: false };
			try {
				await dial(link);
			} catch (error) {
				manager("DELETE", leasePath(box, lease)).catch(() => {});
				throw error;
			}
			if (!closed) {
				renewal = setInterval(() => {
					manager("PUT", leasePath(box, lease), { ttlSeconds: LEASE_TTL_SECONDS }).catch((error) => {
						gone ||= isGone(error);
					});
				}, LEASE_RENEW_MS);
				renewal.unref();
			}
			return link;
		};
		const ready = connect(true);
		const session: Session = {
			ready,
			failure: undefined,
			stale: () => gone || link?.broken === true,
			close: () => {
				closed = true;
				clearInterval(renewal);
				const release = ready
					.then((open) => {
						if (open === null) return;
						const control = spawn("ssh", [...sshArguments(open), "-O", "exit", "--", open.sshTarget], {
							stdio: "ignore",
						});
						const ended = new Promise((resolve) => control.on("error", resolve).on("exit", resolve));
						return Promise.all([ended, manager("DELETE", leasePath(open, lease))]);
					})
					.catch(() => {}); // The lease expires on its own.
				closing.add(release);
				release.finally(() => closing.delete(release));
			},
		};
		ready.catch((error) => {
			session.failure = error;
			if (current === session) current = undefined;
		});
		return session;
	};

	const session = (): Session => {
		if (current?.stale()) {
			current.close();
			current = undefined;
		}
		if (!current) latest = current = openSession();
		return current;
	};

	const drop = () => {
		if (--holders > 0 || !current) return;
		// Without a lease the manager may stop the VM, so the next use has to ask for it again.
		current.close();
		current = undefined;
	};

	/** Run `use` in the sandbox under a lease, or with null when the thread uses the host. */
	const withLink = async <T>(
		signal: AbortSignal | undefined,
		use: (link: Link | null) => Promise<T>,
	): Promise<T> => {
		if (mode === "local") return use(null);
		if (shutdown.signal.aborted) throw new Error("The session has ended");
		holders++;
		try {
			return await use(await abortable(session().ready, signal));
		} finally {
			drop();
		}
	};

	/** Replace a built-in tool by one that follows the thread's mode. The model sees the same declaration. */
	const route = <P extends TSchema, D, S>(
		create: (cwd: string, settings: Settings) => ToolDefinition<P, D, S>,
		inGuest: GuestTool<P, D>,
	) => {
		pi.registerTool<P, D, S>({
			...create(process.cwd(), {}),
			// Pi's own selection of built-in tools stays in charge.
			defaultActive: false,
			execute: (id, params, signal, onUpdate, ctx) =>
				withLink(signal, (link) =>
					link
						? inGuest(link, id, params, signal, onUpdate, ctx)
						: create(ctx.cwd, pi.getSettings()).execute(id, params, signal, onUpdate, ctx),
				),
		});
	};
	const autoResizeImages = (settings: Settings) => settings.images?.autoResize ?? true;

	route(
		(cwd, settings) =>
			createBashToolDefinition(cwd, {
				commandPrefix: settings.shellCommandPrefix,
				shellPath: settings.shellPath?.replace(/^~(?=\/|$)/, () => homedir()),
			}),
		async (link, id, params, signal, onUpdate, ctx) => {
			const tool = createBashToolDefinition(ctx.cwd, {
				commandPrefix: pi.getSettings().shellCommandPrefix,
				operations: { exec: guestShell(link) },
			});
			try {
				const result = await tool.execute(id, params, signal, onUpdate, ctx);
				const [block] = result.content;
				if (!result.details?.fullOutputPath || block?.type !== "text") return result;
				const text = await moveFullOutput(link, block.text, signal);
				const path = FULL_OUTPUT.exec(text)?.[1];
				const structured = result.structuredContent;
				return {
					...result,
					content: [{ type: "text", text }],
					structuredContent:
						isRecord(structured) && path !== undefined && "full_output_path" in structured
							? { ...structured, full_output_path: path }
							: structured,
				};
			} catch (error) {
				if (signal?.aborted || link.broken) throw error;
				throw new Error(await moveFullOutput(link, messageOf(error), signal), { cause: error });
			}
		},
	);

	route(
		(cwd, settings) => createReadToolDefinition(cwd, { autoResizeImages: autoResizeImages(settings) }),
		(link, id, params, signal, onUpdate, ctx) => {
			let content: Buffer = Buffer.alloc(0);
			const tool = createReadToolDefinition(ctx.cwd, {
				autoResizeImages: autoResizeImages(pi.getSettings()),
				operations: {
					access: async (hostPath) => {
						const host = await readableHostFile(readRoots, hostPath);
						content = host
							? await readFile(host)
							: await readGuestFile(link, guestPath(link, ctx.cwd, params.path), signal);
					},
					detectImageMimeType: async () => {
						const sample = join(link.directory, randomUUID());
						await writeFile(sample, content.subarray(0, IMAGE_SNIFF_BYTES), { mode: 0o600 });
						try {
							return await detectSupportedImageMimeTypeFromFile(sample);
						} finally {
							await rm(sample, { force: true });
						}
					},
					readFile: async () => content,
				},
			});
			return tool.execute(id, params, signal, onUpdate, ctx);
		},
	);

	route(
		(cwd) => createWriteToolDefinition(cwd),
		(link, id, params, signal, onUpdate, ctx) => {
			const path = guestPath(link, ctx.cwd, params.path);
			const tool = createWriteToolDefinition(link.workspace, {
				operations: {
					mkdir: async () => {}, // Part of the save.
					writeFile: (_path, content) => writeGuestFile(link, path, content, signal),
				},
			});
			return tool.execute(id, { ...params, path }, signal, onUpdate, ctx);
		},
	);

	route(
		(cwd) => createEditToolDefinition(cwd),
		(link, id, params, signal, onUpdate, ctx) => {
			const path = guestPath(link, ctx.cwd, params.path);
			let content: Buffer = Buffer.alloc(0);
			const tool = createEditToolDefinition(link.workspace, {
				operations: {
					access: async () => {
						content = await readGuestFile(link, path, signal);
					},
					readFile: async () => content,
					writeFile: (_path, text) => writeGuestFile(link, path, text, signal),
				},
			});
			return tool.execute(id, { ...params, path }, signal, onUpdate, ctx);
		},
	);

	route(
		(cwd) => createGrepToolDefinition(cwd),
		(link, _id, params, signal, _onUpdate, ctx) =>
			guestGrep(link, params, guestPath(link, ctx.cwd, params.path || "."), signal),
	);

	route(
		(cwd) => createFindToolDefinition(cwd),
		async (link, id, params, signal, onUpdate, ctx) => {
			const path = guestPath(link, ctx.cwd, params.path || ".");
			const tool = createFindToolDefinition(link.workspace, {
				operations: {
					exists: () => true, // fd reports a missing directory.
					glob: (pattern, _cwd, { limit }) => guestFind(link, pattern, path, limit, signal),
				},
			});
			const result = await tool.execute(id, { ...params, path }, signal, onUpdate, ctx);
			const limit = result.details?.resultLimitReached;
			const [block] = result.content;
			if (limit === undefined || block?.type !== "text") return result;
			// Pi gives this advice only with its own fd.
			const notice = `${limit} results limit reached`;
			const at = block.text.lastIndexOf(notice) + notice.length;
			const advice = `. Use limit=${limit * 2} for more, or refine pattern`;
			return {
				...result,
				content: [{ type: "text", text: block.text.slice(0, at) + advice + block.text.slice(at) }],
			};
		},
	);

	route(
		(cwd) => createLsToolDefinition(cwd),
		(link, id, params, signal, onUpdate, ctx) => {
			const path = guestPath(link, ctx.cwd, params.path || ".");
			let entries: Listing = "missing";
			const tool = createLsToolDefinition(link.workspace, {
				operations: {
					exists: async () => {
						entries = await listGuestDirectory(link, path, signal);
						return entries !== "missing";
					},
					stat: (entry) => {
						if (typeof entries === "string") return { isDirectory: () => false };
						const type = entry === path ? "d" : entries.get(posix.basename(entry));
						if (type === "x") throw fileError("ENOENT", "no such file or directory", entry);
						return { isDirectory: () => type === "d" };
					},
					readdir: () => (typeof entries === "string" ? [] : [...entries.keys()]),
				},
			});
			return tool.execute(id, { ...params, path }, signal, onUpdate, ctx);
		},
	);

	const registerKeepalive = () =>
		pi.registerTool({
			name: "sandbox_keepalive",
			label: "sandbox_keepalive",
			description:
				"Keep this thread's VM running for the given number of hours, so that background work and servers survive after your turn ends. Without it an idle VM stops. A new call replaces the previous period.",
			parameters: Type.Object({
				hours: Type.Number({ minimum: 1, maximum: 24, description: "Hours from now (1-24)" }),
			}),
			execute: (_id, { hours }, signal) =>
				withLink(signal, async (link) => {
					if (!link) throw new Error("This thread has no VM");
					const ttlSeconds = Math.round(hours * 3600);
					await manager("PUT", leasePath(link, "keepalive"), { ttlSeconds });
					const until = new Date(Date.now() + ttlSeconds * 1000).toISOString();
					return { content: [{ type: "text", text: `The VM stays running until ${until}.` }], details: undefined };
				}),
		});

	pi.on("tool_call", async (event) => {
		if (event.toolName !== "powershell") return undefined;
		if (mode === undefined) await ensure();
		return mode === "local" ? undefined : { block: true, reason: "The VM has no PowerShell. Use bash." };
	});

	pi.on("user_bash", async () => {
		if (mode === undefined) await ensure();
		if (mode === "local") return undefined;
		const exec: BashOperations["exec"] = (command, cwd, options) =>
			withLink(options.signal, async (link) => {
				if (!link) throw new Error("This thread has no VM");
				return guestShell(link)(command, cwd, options);
			});
		return { operations: { exec } };
	});

	pi.on("session_start", () => {
		ensure().catch(() => {}); // The first tool call asks again and reports the error.
	});

	pi.on("agent_start", () => {
		if (inTurn || mode === "local") return;
		inTurn = true;
		holders++;
		session();
	});

	pi.on("agent_end", () => {
		if (!inTurn) return;
		inTurn = false;
		drop();
	});

	// The wait for a new VM belongs here and not in before_agent_start: a client can abort it, and Pi has already
	// answered the prompt command.
	pi.on("context_with_system", async (event, ctx) => {
		const session = latest;
		if (mode === "local" || !session) return undefined;
		// Later turns do not wait: their sandbox is the one from before.
		if (!known) await abortable(session.ready, ctx.signal).catch(() => {});
		if (!known && !session.failure) return undefined; // The host, or an abort.
		const facts =
			known && !session.failure
				? `Your tools run in this thread's own Linux VM (Arch Linux, x86_64) as root, not on the user's computer. The working directory is ${known.workspace}.
Docker, Chromium and agent-browser are installed in the VM.
A server that listens on 0.0.0.0 in the VM is reachable at http://${known.previewHost}:<port>.`
				: `Your tools run in this thread's own Linux VM, which is not available now: ${session.failure?.message}
File and shell tools fail until it is back. They never run on the user's computer.`;
		const directories = hostDirectories(ctx.cwd).sort((a, b) => b.length - a.length);
		const names = directories.map((path) => path.replace(/[\\^$.*+?()[\]{}|]/g, "\\$&"));
		const pattern = new RegExp(`(?<![\\w./~-])(?:${names.join("|")})(?![\\w-]|\\.\\w)`, "g");
		const hostRoots = readRoots.filter((root) => !directories.includes(root));
		const workspace = known?.workspace;
		const relocate = (text: string) =>
			workspace === undefined
				? text
				: text.replace(pattern, (match: string, offset: number) =>
						hostRoots.some((root) => text.startsWith(root, offset)) ? match : workspace,
					);
		let leading = true;
		const messages = event.messages.map((message) => {
			if (message.role !== "system") return message;
			const sections = Object.fromEntries(
				Object.entries(message.sections ?? {}).map(([name, text]) => [name, text === null ? null : relocate(text)]),
			);
			if (leading) sections.sandbox = `<sandbox>\n${facts}\n</sandbox>`;
			leading = false;
			const content =
				typeof message.content === "string"
					? relocate(message.content)
					: message.content.map((block) => ({ ...block, text: relocate(block.text) }));
			return { ...message, content, sections };
		});
		return { messages };
	});

	pi.on("session_shutdown", async () => {
		shutdown.abort(new Error("The session has ended"));
		current?.close();
		current = undefined;
		await Promise.race([
			Promise.allSettled(closing),
			new Promise((resolve) => setTimeout(resolve, SHUTDOWN_TIMEOUT_MS)),
		]);
		if (directory) rmSync(directory, { recursive: true, force: true });
	});
}
