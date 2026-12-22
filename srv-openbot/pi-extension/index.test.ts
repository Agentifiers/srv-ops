/**
 * Runs the real Pi in RPC mode against a fake model endpoint, a fake srv-openbot socket and a fake `ssh` that executes
 * the remote command on this machine. The "guest" is a scratch directory with its own environment.
 *
 *   node --test index.test.ts          PI_CLI names the Pi command, by default the one in /tmp/pi-cli.
 */

import assert from "node:assert/strict";
import { type ChildProcess, spawn, spawnSync } from "node:child_process";
import {
	chmodSync,
	existsSync,
	lstatSync,
	mkdirSync,
	mkdtempSync,
	readdirSync,
	readFileSync,
	realpathSync,
	rmSync,
	statSync,
	symlinkSync,
	writeFileSync,
} from "node:fs";
import { createServer, type Server } from "node:http";
import { dirname, join } from "node:path";
import { createInterface } from "node:readline";
import { after, describe, test } from "node:test";
import { setTimeout as sleep } from "node:timers/promises";

const PI_CLI = process.env.PI_CLI ?? "/tmp/pi-cli/node_modules/.bin/pi";
const EXTENSION = join(import.meta.dirname, "index.ts");
const HOSTILE = `sp ace 'single' "double" $HOME \`id\` \\ new\nline`;
const which = (name: string) => spawnSync("which", [name], { encoding: "utf8" }).stdout.trim();
const RG = which("rg");
const FD = which("fd");

const FAKE_SSH = `#!/bin/bash
root=$(cd "$(dirname "$0")/.." && pwd)
printf '%s\\0' "$@" >"$root/ssh-log/$$" # A file each: calls overlap.
for argument in "$@"; do [ "$argument" = -O ] && exit 0; done
if [ -e "$root/unreachable" ]; then echo "ssh: connect to host vm-test port 22: Host is down" >&2; exit 255; fi
if [ -e "$root/no-files" ]; then echo "@openbot exit 66" >&2; exit 0; fi
cd "$root/guest" || exit 255
exec env -i HOME="$root/guest" PATH="$root/guest/bin:/usr/bin:/bin" GUEST=yes bash -c "\${@: -1}"
`;

interface Call {
	name: string;
	args: Record<string, unknown>;
}
interface ToolResult {
	text: string;
	isError: boolean;
	details?: { fullOutputPath?: string };
}
interface ChatRequest {
	messages: Array<{ role: string; content: string | Array<{ type: string; text?: string }> }>;
	tools?: Array<{ function: { name: string } }>;
}
interface ManagerRequest {
	method: string;
	url: string;
	body: Record<string, unknown> | undefined;
}
type Reply = { status?: number; body?: unknown };
type RpcRecord = Record<string, any>;

interface Options {
	/** Answers for the manager; undefined uses the default for a VM. */
	manager?: (request: ManagerRequest) => Reply | undefined;
	/** Do not listen on the manager's socket yet. */
	managerDown?: boolean;
	/** Replaces the sandbox variables. */
	variables?: Record<string, string>;
	extension?: boolean;
	readRoots?: string[];
	/** Renew leases after this many milliseconds and not after 30 seconds. */
	renewEvery?: number;
}

const cleanups: Array<() => Promise<void> | void> = [];
after(async () => {
	for (const cleanup of cleanups.reverse()) await cleanup();
});

async function until(what: string, check: () => boolean, ms = 10_000): Promise<void> {
	const deadline = Date.now() + ms;
	while (!check()) {
		if (Date.now() > deadline) throw new Error(`Timed out: ${what}`);
		await sleep(20);
	}
}

function alive(pid: number): boolean {
	try {
		process.kill(pid, 0);
		return true;
	} catch {
		return false;
	}
}

function snapshot(directory: string): Record<string, string> {
	const files: Record<string, string> = {};
	for (const name of readdirSync(directory, { recursive: true, encoding: "utf8" })) {
		const path = join(directory, name);
		files[name] = lstatSync(path).isFile() ? readFileSync(path, "utf8") : "";
	}
	return files;
}

class Harness {
	readonly root = realpathSync(mkdtempSync("/tmp/pi-ext-test-"));
	readonly host = join(this.root, "host dir", "project");
	readonly workspace = join(this.root, "guest", "workspace");
	readonly socket = join(this.root, "m.sock");
	readonly managerLog: ManagerRequest[] = [];
	readonly requests: ChatRequest[] = [];
	readonly records: RpcRecord[] = [];
	readonly options: Options;
	pi!: ChildProcess;
	stderr = "";
	#steps: Call[][] = [];
	#nextId = 0;
	#manager: Server;
	#endpoint: Server;

	constructor(options: Options) {
		this.options = options;
		this.#manager = createServer((request, response) => {
			const chunks: Buffer[] = [];
			request.on("data", (chunk) => chunks.push(chunk));
			request.on("end", () => {
				const text = Buffer.concat(chunks).toString();
				const entry = { method: request.method ?? "", url: request.url ?? "", body: text ? JSON.parse(text) : undefined };
				this.managerLog.push(entry);
				const reply = options.manager?.(entry) ?? this.defaultReply(entry);
				response.writeHead(reply.status ?? 200, { "content-type": "application/json" });
				response.end(reply.body === undefined ? undefined : JSON.stringify(reply.body));
			});
		});
		this.#endpoint = createServer((request, response) => {
			const chunks: Buffer[] = [];
			request.on("data", (chunk) => chunks.push(chunk));
			request.on("end", () => {
				this.requests.push(JSON.parse(Buffer.concat(chunks).toString()));
				const calls = this.#steps.shift();
				const send = (delta: object, finish: string | null) =>
					response.write(
						`data: ${JSON.stringify({ id: "c", object: "chat.completion.chunk", created: 0, model: "fake-coder", choices: [{ index: 0, delta, finish_reason: finish }] })}\n\n`,
					);
				response.writeHead(200, { "content-type": "text/event-stream" });
				if (calls) {
					const tool_calls = calls.map((call, index) => ({
						index,
						id: `call_${this.#nextId++}`,
						type: "function",
						function: { name: call.name, arguments: JSON.stringify(call.args) },
					}));
					send({ role: "assistant", tool_calls }, null);
					send({}, "tool_calls");
				} else {
					send({ role: "assistant", content: "done" }, null);
					send({}, "stop");
				}
				response.end("data: [DONE]\n\n");
			});
		});
	}

	get sandbox() {
		return {
			id: "box 1",
			vm: "vm-test",
			host: "h",
			state: "ready",
			sshTarget: "root@vm-test",
			workspace: this.workspace,
			previewHost: "vm-test",
		};
	}

	defaultReply({ method, url }: ManagerRequest): Reply {
		if (url === "/v1/sandboxes/ensure") return { body: { mode: "vm", sandbox: this.sandbox } };
		return method === "DELETE" ? { status: 204 } : { body: {} };
	}

	listenManager(): Promise<void> {
		return new Promise((resolve) => this.#manager.listen(this.socket, resolve));
	}

	async start(): Promise<this> {
		const { root, options } = this;
		for (const directory of ["bin", "agent", "ssh-log", "guest/bin", "guest/workspace"])
			mkdirSync(join(root, directory), { recursive: true });
		mkdirSync(this.host, { recursive: true });
		writeFileSync(join(this.host, "canary.txt"), "host canary\n");
		writeFileSync(join(this.workspace, "guest.txt"), "guest file\n");
		writeFileSync(join(root, "bin/ssh"), FAKE_SSH, { mode: 0o755 });
		symlinkSync(which("bash"), join(root, "guest/bin/bash"));
		if (RG) symlinkSync(realpathSync(RG), join(root, "guest/bin/rg"));
		if (FD) symlinkSync(realpathSync(FD), join(root, "guest/bin/fd"));
		else writeFileSync(join(root, "guest/bin/fd"), '#!/bin/bash\nexec find "${@: -1}" -name "${@: -2:1}"\n', { mode: 0o755 });

		if (!options.managerDown) await this.listenManager();
		await new Promise<void>((resolve) => this.#endpoint.listen(0, "127.0.0.1", resolve));
		const address = this.#endpoint.address();
		if (!address || typeof address === "string") throw new Error("The fake endpoint has no port");
		const fake = {
			baseUrl: `http://127.0.0.1:${address.port}/v1`,
			api: "openai-completions",
			apiKey: "sk-host-secret",
			models: [{ id: "fake-coder", contextWindow: 4_000_000 }],
		};
		writeFileSync(join(root, "agent/models.json"), JSON.stringify({ providers: { fake } }));
		writeFileSync(join(root, "agent/settings.json"), JSON.stringify({ retry: { enabled: false } }));

		const env: NodeJS.ProcessEnv = { ...process.env };
		for (const name of Object.keys(env)) if (/^(OPENBOT|PI)_/.test(name)) delete env[name];
		const variables = options.variables ?? {
			OPENBOT_SANDBOX_SOCKET: this.socket,
			OPENBOT_SANDBOX_EXTENSION: EXTENSION,
			OPENBOT_SANDBOX_SERVER_ID: "server-1",
			OPENBOT_SANDBOX_AGENT_ID: "agent-1",
			OPENBOT_SANDBOX_THREAD_ID: "thread-1",
			OPENBOT_SANDBOX_MAIN: "1",
			OPENBOT_SANDBOX_LOCAL_READ_ROOTS: JSON.stringify(options.readRoots ?? []),
		};
		Object.assign(env, variables, {
			PATH: `${join(root, "bin")}:${process.env.PATH}`,
			PI_CODING_AGENT_DIR: join(root, "agent"),
			PI_OFFLINE: "1",
			HOST_SECRET: "host-secret",
		});
		if (options.renewEvery !== undefined) {
			const shim = `const original = globalThis.setInterval; globalThis.setInterval = (run, ms, ...rest) => original(run, ms === 30000 ? ${options.renewEvery} : ms, ...rest);`;
			env.NODE_OPTIONS = `--import=data:text/javascript,${encodeURIComponent(shim)}`;
		}
		const args = ["--mode", "rpc", "--no-session", "--model", "fake/fake-coder", "--tools", "+grep,+find,+ls"];
		if (options.extension !== false) args.push("--extension", EXTENSION);
		this.pi = spawn(PI_CLI, args, { cwd: this.host, env, stdio: "pipe" });
		this.pi.stderr?.on("data", (data) => {
			this.stderr += data;
		});
		createInterface({ input: this.pi.stdout! }).on("line", (line) => this.records.push(JSON.parse(line)));
		cleanups.push(() => this.stop());
		return this;
	}

	async record(what: string, match: (record: RpcRecord) => boolean, from = 0, ms = 20_000): Promise<RpcRecord> {
		let found: RpcRecord | undefined;
		await until(
			`${what}\n${this.stderr}`,
			() => {
				if (this.pi.exitCode !== null) throw new Error(`Pi exited while waiting for ${what}\n${this.stderr}`);
				found = this.records.slice(from).find(match);
				return found !== undefined;
			},
			ms,
		);
		return found!;
	}

	send(command: RpcRecord): string {
		const id = `r${this.#nextId++}`;
		this.pi.stdin?.write(`${JSON.stringify({ id, ...command })}\n`);
		return id;
	}

	async rpc(command: RpcRecord): Promise<RpcRecord> {
		const from = this.records.length;
		const id = this.send(command);
		return this.record(`the answer to ${command.type}`, (record) => record.type === "response" && record.id === id, from);
	}

	/** Start a turn in which the model makes these calls, one request per step. */
	begin(...steps: Call[][]): { from: number; settled: () => Promise<void> } {
		this.#steps = steps;
		const from = this.records.length;
		this.send({ type: "prompt", message: "Go." });
		return { from, settled: async () => void (await this.record("the end of the turn", (r) => r.type === "agent_settled", from)) };
	}

	async turn(...steps: Call[][]): Promise<ToolResult[]> {
		const { from, settled } = this.begin(...steps);
		await settled();
		return this.records
			.slice(from)
			.filter((record) => record.type === "tool_execution_end")
			.map(({ result, isError }) => ({
				text: result.content.map((block: { text?: string }) => block.text ?? "").join("\n"),
				isError,
				details: result.details,
			}));
	}

	async call(name: string, args: Record<string, unknown>): Promise<ToolResult> {
		const [result] = await this.turn([{ name, args }]);
		assert.ok(result, `${name} gave no result\n${this.stderr}`);
		return result;
	}

	systemPrompt(index = -1): string {
		const messages = this.requests.at(index)?.messages ?? [];
		return messages
			.filter(({ role }) => role === "system" || role === "developer")
			.map(({ content }) => (typeof content === "string" ? content : content.map(({ text }) => text).join("\n")))
			.join("\n");
	}

	leases(method: string): string[] {
		return this.managerLog.filter((r) => r.method === method && r.url.includes("/leases/turn-")).map((r) => r.url);
	}

	ensures(): ManagerRequest[] {
		return this.managerLog.filter(({ url }) => url === "/v1/sandboxes/ensure");
	}

	sshLog(): string[][] {
		const directory = join(this.root, "ssh-log");
		return readdirSync(directory).map((name) => readFileSync(join(directory, name), "utf8").split("\0"));
	}

	async exit(): Promise<void> {
		if (this.pi.exitCode !== null || this.pi.signalCode !== null) return;
		const exited = new Promise((resolve) => this.pi.once("exit", resolve));
		this.pi.stdin?.end();
		await Promise.race([exited, sleep(8_000, undefined, { ref: false }).then(() => this.pi.kill("SIGKILL"))]);
	}

	async stop(): Promise<void> {
		await this.exit();
		this.#manager.closeAllConnections();
		this.#manager.close();
		this.#endpoint.closeAllConnections();
		this.#endpoint.close();
		rmSync(this.root, { recursive: true, force: true });
	}
}

const start = (options: Options = {}) => new Harness(options).start();

const EVERY_TOOL: Call[] = [
	{ name: "bash", args: { command: "echo ran > ran.txt; cat canary.txt" } },
	{ name: "write", args: { path: "written.txt", content: "text\n" } },
	{ name: "edit", args: { path: "canary.txt", edits: [{ oldText: "host", newText: "changed" }] } },
	{ name: "read", args: { path: "canary.txt" } },
	{ name: "grep", args: { pattern: "canary" } },
	{ name: "find", args: { pattern: "canary.txt" } },
	{ name: "ls", args: {} },
];

/** Every tool and the user's own shell command fail with `message`, and nothing happens on the host. */
async function assertNothingRuns(harness: Harness, message: RegExp): Promise<void> {
	const before = snapshot(harness.host);
	const results = await harness.turn(EVERY_TOOL);
	assert.equal(results.length, EVERY_TOOL.length);
	for (const result of results) {
		assert.equal(result.isError, true, result.text);
		assert.match(result.text, message);
		assert.doesNotMatch(result.text, /host canary/);
	}
	const answer = await harness.rpc({ type: "bash", command: "echo ran > ran.txt" });
	assert.equal(answer.success, false);
	assert.match(answer.error, message);
	assert.deepEqual(snapshot(harness.host), before);
}

describe("in a VM", async () => {
	const h = await start();

	test("every tool works on the guest and leaves the host alone", async () => {
		const before = snapshot(h.host);
		const guest = (path: string) => readFileSync(join(h.workspace, path), "utf8");

		assert.deepEqual(await h.call("write", { path: "deep/er/new.txt", content: "one\ntwo\n" }).then((r) => r.isError), false);
		assert.equal(guest("deep/er/new.txt"), "one\ntwo\n");
		assert.equal((await h.call("read", { path: "deep/er/new.txt" })).text, "one\ntwo\n");
		const edited = await h.call("edit", { path: "deep/er/new.txt", edits: [{ oldText: "two", newText: "2" }] });
		assert.equal(edited.isError, false, edited.text);
		assert.equal(guest("deep/er/new.txt"), "one\n2\n");
		const shell = await h.call("bash", { command: 'pwd; echo "$GUEST:$PI_MODEL:$HOST_SECRET:"; echo x > shell.txt' });
		assert.equal(shell.text, `${h.workspace}\nyes:fake-coder::\n`);
		assert.equal(guest("shell.txt"), "x\n");
		assert.equal((await h.call("ls", {})).text, "deep/\nguest.txt\nshell.txt");
		assert.equal((await h.call("find", { pattern: "new.txt" })).text, "deep/er/new.txt");
		if (RG) assert.equal((await h.call("grep", { pattern: "guest" })).text, "guest.txt:1: guest file");
		const user = await h.rpc({ type: "bash", command: "pwd; cat shell.txt; exit 4" });
		assert.equal(user.data.output, `${h.workspace}\nx\n`);
		assert.equal(user.data.exitCode, 4);

		assert.deepEqual(snapshot(h.host), before);
		assert.equal((await h.call("read", { path: "canary.txt" })).isError, true);
	});

	test("maps the local directory on a path boundary and leaves other absolute paths alone", async () => {
		const sibling = `${h.host}-sibling/file.txt`;
		await h.call("write", { path: join(h.host, "mapped.txt"), content: "mapped" });
		assert.equal(readFileSync(join(h.workspace, "mapped.txt"), "utf8"), "mapped");
		assert.equal(existsSync(join(h.host, "mapped.txt")), false);
		// The fake guest shares the file system, so an unmapped path shows up where it says.
		await h.call("write", { path: sibling, content: "as is" });
		assert.equal(readFileSync(sibling, "utf8"), "as is");
		await h.call("write", { path: "../outside.txt", content: "up" });
		assert.equal(readFileSync(join(h.root, "guest/outside.txt"), "utf8"), "up");
	});

	test("paths with spaces, quotes, $ and newlines", async () => {
		const path = `${HOSTILE}/${HOSTILE}.txt`;
		assert.equal((await h.call("write", { path, content: `needle ${HOSTILE}` })).isError, false);
		assert.equal(readFileSync(join(h.workspace, path), "utf8"), `needle ${HOSTILE}`);
		assert.equal((await h.call("read", { path })).text, `needle ${HOSTILE}`);
		assert.equal((await h.call("edit", { path, edits: [{ oldText: "$HOME", newText: "$&" }] })).isError, false);
		assert.equal(readFileSync(join(h.workspace, path), "utf8"), `needle ${HOSTILE.replace("$HOME", () => "$&")}`);
		assert.equal((await h.call("ls", { path: HOSTILE })).text, `${HOSTILE}.txt`);
		if (RG) assert.match((await h.call("grep", { pattern: "'single' \"double\" $&", literal: true, path: HOSTILE })).text, /:1: needle/);
		assert.match((await h.call("find", { pattern: "*.txt", path: HOSTILE })).text, /sp ace/);
		assert.equal((await h.call("bash", { command: `printf %s 'a'"$((1+1))"$'\\n'"\\$x"` })).text, "a2\n$x");
	});

	test("files and commands over 1 MB", async () => {
		const content = `${"0123456789abcdef é\n".repeat(90_000)}end`;
		assert.ok(Buffer.byteLength(content) > 1_500_000);
		assert.equal((await h.call("write", { path: "big.txt", content })).isError, false);
		assert.equal(readFileSync(join(h.workspace, "big.txt"), "utf8"), content);
		assert.equal((await h.call("read", { path: "big.txt", offset: 90_001 })).text, "end");
		assert.equal((await h.call("edit", { path: "big.txt", edits: [{ oldText: "end", newText: "END" }] })).isError, false);
		assert.equal(readFileSync(join(h.workspace, "big.txt"), "utf8"), content.replace("end", "END"));
		const command = `cat > heredoc.txt <<'EOF'\n${content}\nEOF\nwc -c < heredoc.txt`;
		assert.equal((await h.call("bash", { command })).text.trim(), String(Buffer.byteLength(content) + 1));
	});

	test("a write keeps the mode, follows a link and leaves no temporary file", async () => {
		const script = join(h.workspace, "modes/script.sh");
		await h.call("write", { path: "modes/script.sh", content: "old" });
		chmodSync(script, 0o751);
		symlinkSync("script.sh", join(h.workspace, "modes/link"));
		await h.call("write", { path: "modes/link", content: "new" });
		assert.equal(readFileSync(script, "utf8"), "new");
		assert.equal(statSync(script).mode & 0o777, 0o751);
		assert.equal(lstatSync(join(h.workspace, "modes/link")).isSymbolicLink(), true);
		assert.deepEqual(readdirSync(join(h.workspace, "modes")).sort(), ["link", "script.sh"]);
		assert.match((await h.call("write", { path: "modes", content: "x" })).text, /EISDIR/);
	});

	test("exit codes come from the command, also 255 and signals", async () => {
		for (const [command, code] of [["exit 3", 3], ["echo out; exit 255", 255], ["kill -TERM $$", 143]] as const) {
			const result = await h.call("bash", { command });
			assert.equal(result.isError, true);
			assert.match(result.text, new RegExp(`Command exited with code ${code}$`));
		}
		assert.match((await h.call("bash", { command: "if" })).text, /syntax error/);
		assert.equal((await h.call("bash", { command: "echo out; echo err >&2; echo out" })).text, "out\nerr\nout\n");
		// Interrupts must reach programs: a shell without job control starts background jobs that ignore them.
		assert.match((await h.call("bash", { command: "bash -c 'kill -INT $$; echo ignored'" })).text, /^\(no output\)[^]*code 130$/);
	});

	test("bash output arrives while the command runs", async () => {
		const { from, settled } = h.begin([{ name: "bash", args: { command: "echo first; while [ ! -e go ]; do sleep 0.05; done; echo second" } }]);
		await h.record(
			"a partial result",
			(r) => r.type === "tool_execution_update" && r.partialResult.content[0]?.text === "first\n",
			from,
		);
		writeFileSync(join(h.workspace, "go"), "");
		await settled();
	});

	test("parallel calls keep their own output and exit code", async () => {
		const numbers = Array.from({ length: 16 }, (_, index) => index);
		const results = await h.turn(numbers.map((n) => ({ name: "bash", args: { command: `sleep 0.2; echo call ${n}; exit ${n}` } })));
		const texts = numbers.map((n) => `call ${n}\n${n > 0 ? `\n\nCommand exited with code ${n}` : ""}`);
		assert.deepEqual(results.map(({ text }) => text).sort(), texts.sort());
	});

	test("a background process neither blocks the call nor dies with it", async () => {
		const began = Date.now();
		const result = await h.call("bash", { command: "sleep 30 & echo $!" });
		assert.ok(Date.now() - began < 5_000);
		const pid = Number(result.text);
		assert.equal(alive(pid), true);
		process.kill(pid);
	});

	test("truncated output can be read in the guest", async () => {
		const result = await h.call("bash", { command: "seq 1 3000" });
		const path = /Full output: (.*)\]/.exec(result.text)?.[1] ?? "";
		assert.equal(dirname(path), "/tmp");
		try {
			assert.equal((await h.call("read", { path, offset: 1, limit: 1 })).text.split("\n")[0], "1");
			assert.equal(readFileSync(path, "utf8").trimEnd().split("\n").length, 3000);
		} finally {
			rmSync(path, { force: true });
		}
	});

	const TREE = 'echo $$ >> pids; (sleep 60 & echo $! >> pids; wait) & echo $! >> pids; echo ready; wait';
	const pids = () => {
		const path = join(h.workspace, "pids");
		return existsSync(path) ? readFileSync(path, "utf8").trim().split("\n").map(Number) : [];
	};
	const assertTreeDies = async (stop: () => Promise<void>) => {
		rmSync(join(h.workspace, "pids"), { force: true });
		await stop();
		assert.equal(pids().length, 3);
		await until("the remote processes to die", () => !pids().some(alive), 3_000);
	};

	test("a timeout kills the remote process group", () =>
		assertTreeDies(async () => {
			const result = await h.call("bash", { command: TREE, timeout: 1 });
			assert.equal(result.text, "ready\n\n\nCommand timed out after 1 seconds");
		}));

	test("an abort kills the remote process group", () =>
		assertTreeDies(async () => {
			const { from, settled } = h.begin([{ name: "bash", args: { command: TREE } }]);
			await until("the command", () => pids().length === 3);
			await h.rpc({ type: "abort" });
			await settled();
			const end = await h.record("the result", (r) => r.type === "tool_execution_end", from);
			assert.match(end.result.content[0].text, /Command aborted$/);
		}));

	test("an abort kills the user's own command", () =>
		assertTreeDies(async () => {
			const from = h.records.length;
			const id = h.send({ type: "bash", command: TREE });
			await until("the command", () => pids().length === 3);
			await h.rpc({ type: "abort_bash" });
			const answer = await h.record("the answer", (r) => r.type === "response" && r.id === id, from);
			assert.equal(answer.data.cancelled, true);
		}));

	test("the model learns where it is", async () => {
		await h.turn();
		const prompt = h.systemPrompt();
		assert.ok(prompt.includes(`<cwd>\n${h.workspace}\n</cwd>`), prompt);
		assert.equal(prompt.includes(h.host), false);
		assert.match(prompt, /own Linux VM .* as root/);
		assert.match(prompt, /Docker, Chromium and agent-browser/);
		assert.match(prompt, /0\.0\.0\.0 .* http:\/\/vm-test:<port>/);
	});

	test("sandbox_keepalive takes a lease of its own", async () => {
		const result = await h.call("sandbox_keepalive", { hours: 5 });
		assert.equal(result.isError, false, result.text);
		const lease = h.managerLog.find(({ url }) => url.endsWith("/leases/keepalive"));
		assert.deepEqual(lease, { method: "PUT", url: "/v1/sandboxes/box%201/leases/keepalive", body: { ttlSeconds: 18_000 } });
		assert.equal((await h.call("sandbox_keepalive", { hours: 25 })).isError, true);
	});

	test("the control socket is short and private, and goes away with the session", async () => {
		await h.call("bash", { command: "true" });
		const paths = h.sshLog().flatMap((entry) => entry.filter((argument) => argument.startsWith("ControlPath=")));
		const path = paths[0]?.slice("ControlPath=".length) ?? "";
		assert.ok(path.length + 17 < 104, path); // ssh adds a random suffix while it binds.
		assert.equal(statSync(dirname(path)).mode & 0o777, 0o700);
		await h.exit();
		assert.equal(existsSync(dirname(path)), false);
		assert.equal(h.managerLog.some(({ method, url }) => method === "DELETE" && url.endsWith("keepalive")), false);
	});
});

test("the end of Pi itself kills the remote process group", async () => {
	const h = await start();
	h.begin([{ name: "bash", args: { command: "echo $$ > pid; sleep 60" } }]);
	const file = join(h.workspace, "pid");
	await until("the command", () => existsSync(file) && readFileSync(file, "utf8") !== "");
	h.pi.kill("SIGKILL");
	await until("the remote command to die", () => !alive(Number(readFileSync(file, "utf8"))), 3_000);
	const control = h.sshLog().flat().find((argument) => argument.startsWith("ControlPath=")) ?? "";
	rmSync(dirname(control.slice("ControlPath=".length)), { recursive: true });
});

describe("leases", () => {
	test("a turn takes, renews and releases a lease, and the next turn asks for the sandbox again", async () => {
		const h = await start({ renewEvery: 100 });
		await h.call("bash", { command: "sleep 0.6" });
		await until("the release", () => h.leases("DELETE").length === 1);
		const [lease] = h.leases("DELETE");
		assert.match(lease ?? "", /^\/v1\/sandboxes\/box%201\/leases\/turn-[0-9a-f-]+$/);
		assert.ok(h.leases("PUT").length >= 4, `${h.leases("PUT").length} renewals`);
		assert.ok(h.leases("PUT").every((url) => url === lease));
		assert.deepEqual(h.managerLog.find(({ method }) => method === "PUT")?.body, { ttlSeconds: 120 });
		assert.deepEqual(h.ensures()[0]?.body, { serverId: "server-1", agentId: "agent-1", threadId: "thread-1", main: true });

		const renewals = h.leases("PUT").length;
		const ensures = h.ensures().length;
		await sleep(300);
		assert.equal(h.leases("PUT").length, renewals, "renewed after the release");
		await h.call("bash", { command: "true" });
		assert.equal(h.ensures().length, ensures + 1);

		await h.rpc({ type: "bash", command: "true" });
		await until("the release after a command outside a turn", () => h.leases("DELETE").length === 3);
		assert.equal(new Set(h.leases("PUT")).size, 3);
	});

	test("the end of the session releases a lease that is in use", async () => {
		const h = await start();
		h.begin([{ name: "bash", args: { command: "touch started; sleep 60" } }]);
		await until("the command", () => existsSync(join(h.workspace, "started")));
		await h.exit();
		assert.deepEqual(h.leases("DELETE"), h.leases("PUT"));
	});

	test("a VM that stops before the lease arrives is asked for again", async () => {
		let refusals = 1;
		const h = await start({
			manager: ({ method }) => (method === "PUT" && refusals-- > 0 ? { status: 409, body: { error: "stopped" } } : undefined),
		});
		assert.equal((await h.call("bash", { command: "echo ok" })).text, "ok\n");
		assert.equal(h.leases("PUT").length, 2);
	});
});

describe("fails closed", () => {
	test("when the manager is down, and recovers", async () => {
		const h = await start({ managerDown: true });
		await assertNothingRuns(h, /srv-openbot is not available: .*(ENOENT|ECONNREFUSED)/);
		assert.match(h.systemPrompt(), /not available now/);
		await h.listenManager();
		assert.equal((await h.call("read", { path: "guest.txt" })).text, "guest file\n");
	});

	test("when ensure fails, and the next call in the same turn asks again", async () => {
		let working = () => false;
		const h = await start({
			manager: ({ url }) => (url.endsWith("ensure") && !working() ? { status: 503, body: { error: "no capacity" } } : undefined),
		});
		await assertNothingRuns(h, /srv-openbot: no capacity/);
		// The manager recovers once the model has seen the first failure of this turn.
		const seen = h.requests.length + 1;
		working = () => h.requests.length > seen;
		const [first, second] = await h.turn(
			[{ name: "bash", args: { command: "echo 1" } }],
			[{ name: "bash", args: { command: "echo 2" } }],
		);
		assert.match(first?.text ?? "", /no capacity/);
		assert.equal(second?.text, "2\n");
	});

	test("when the VM is unreachable, and asks the manager again", async () => {
		const h = await start();
		writeFileSync(join(h.root, "unreachable"), "");
		const before = snapshot(h.host);
		for (const call of EVERY_TOOL) {
			const result = await h.call(call.name, call.args);
			assert.equal(result.isError, true);
			assert.match(result.text, /ssh to root@vm-test failed \(exit 255\): .*Host is down/);
		}
		const answer = await h.rpc({ type: "bash", command: "echo ran > ran.txt" });
		assert.equal(answer.success, false);
		assert.deepEqual(snapshot(h.host), before);

		const ensures = h.ensures().length;
		const [first, second] = await h.turn(
			[{ name: "bash", args: { command: "true" } }],
			[{ name: "bash", args: { command: "true" } }],
		);
		assert.ok(first?.isError && second?.isError);
		assert.ok(h.ensures().length >= ensures + 2, "the second call did not ask again");
		rmSync(join(h.root, "unreachable"));
		assert.equal((await h.call("bash", { command: "echo back" })).text, "back\n");
	});

	test("when only some variables are set", async () => {
		const h = await start({ variables: { OPENBOT_SANDBOX_SOCKET: "/nowhere.sock" } });
		await assertNothingRuns(h, /configuration is incomplete: OPENBOT_SANDBOX_\w+ is not set/);
	});

	test("when the read roots are malformed", async () => {
		const h = await start();
		const variables = {
			OPENBOT_SANDBOX_SOCKET: h.socket,
			OPENBOT_SANDBOX_SERVER_ID: "s",
			OPENBOT_SANDBOX_AGENT_ID: "a",
			OPENBOT_SANDBOX_THREAD_ID: "t",
			OPENBOT_SANDBOX_MAIN: "0",
			OPENBOT_SANDBOX_LOCAL_READ_ROOTS: '["relative"]',
		};
		await assertNothingRuns(await start({ variables }), /LOCAL_READ_ROOTS is not a JSON array/);
	});

	for (const [name, change] of Object.entries({
		"an unknown mode": () => ({ mode: "remote" }),
		"no sandbox": () => ({ mode: "vm" }),
		"an ssh option as the target": (h: Harness) => ({ mode: "vm", sandbox: { ...h.sandbox, sshTarget: "-oProxyCommand=id" } }),
		"a relative workspace": (h: Harness) => ({ mode: "vm", sandbox: { ...h.sandbox, workspace: "workspace" } }),
		"a sandbox that is not ready": (h: Harness) => ({ mode: "vm", sandbox: { ...h.sandbox, state: "failed" } }),
	} satisfies Record<string, (h: Harness) => unknown>)) {
		test(`when the manager answers ${name}`, async () => {
			const h: Harness = new Harness({ manager: ({ url }) => (url.endsWith("ensure") ? { body: change(h) } : undefined) });
			await h.start();
			await assertNothingRuns(h, /malformed|not ready/);
			assert.deepEqual(h.sshLog(), []);
		});
	}

	test("when the manager changes a running thread from vm to local", async () => {
		let answer: Reply | undefined;
		const h = await start({ manager: ({ url }) => (url.endsWith("ensure") ? answer : undefined) });
		assert.equal((await h.call("bash", { command: "echo ok" })).text, "ok\n");
		answer = { body: { mode: "local" } };
		await assertNothingRuns(h, /now says local/);
	});
});

describe("on the host", () => {
	const calls: Call[] = [
		{ name: "write", args: { path: "a/b.txt", content: "one\ntwo needle\nthree\n" } },
		{ name: "edit", args: { path: "a/b.txt", edits: [{ oldText: "one", newText: "1" }] } },
		{ name: "read", args: { path: "a/b.txt", limit: 1 } },
		{ name: "bash", args: { command: "echo out; echo err >&2; exit 7" } },
		{ name: "ls", args: {} },
		{ name: "ls", args: { path: "missing" } },
		...(RG ? [{ name: "grep", args: { pattern: "needle", context: 1 } }] : []),
		...(FD ? [{ name: "find", args: { pattern: "*.txt" } }] : []),
	];
	const observe = async (options: Options) => {
		const h = await start(options);
		const results = await h.turn(...calls.map((call) => [call]));
		const user = await h.rpc({ type: "bash", command: "cat canary.txt; exit 5" });
		const clean = (value: unknown) => JSON.parse(JSON.stringify(value).replaceAll(h.root, "ROOT"));
		const seen = clean({
			results,
			user: user.data,
			files: snapshot(h.host),
			prompt: h.systemPrompt(0),
			tools: h.requests[0]?.tools,
		});
		return { h, seen };
	};

	test("mode local and absent variables are stock Pi", async () => {
		const [stock, local, absent] = await Promise.all([
			observe({ extension: false, variables: {} }),
			observe({ manager: ({ url }) => (url.endsWith("ensure") ? { body: { mode: "local" } } : undefined) }),
			observe({ variables: {} }),
		]);
		assert.match(JSON.stringify(stock.seen.results), /needle/);
		assert.equal(stock.seen.files["a/b.txt"], "1\ntwo needle\nthree\n");
		assert.deepEqual(local.seen, stock.seen);
		assert.deepEqual(absent.seen, stock.seen);
		assert.equal(local.h.managerLog.length, 1, "more than one question to the manager");
		assert.deepEqual(absent.h.managerLog, []);
		assert.deepEqual([...local.h.sshLog(), ...absent.h.sshLog()], []);
	});

	test("the read roots are open to read alone, and not through a link that leaves them", async () => {
		const root = join(realpathSync(mkdtempSync("/tmp/pi-ext-roots-")), "attachments");
		cleanups.push(() => rmSync(dirname(root), { recursive: true, force: true }));
		mkdirSync(root);
		mkdirSync(`${root}-private`);
		writeFileSync(join(root, "note.txt"), "attached\n");
		writeFileSync(`${root}-private/secret.txt`, "secret\n");
		symlinkSync(`${root}-private/secret.txt`, join(root, "escape.txt"));
		symlinkSync("note.txt", join(root, "inner.txt"));
		// The fake guest shares the file system. A log of its reads tells the two apart.
		const h = await start({ readRoots: [root] });
		const reads = () => h.sshLog().filter((entry) => entry.some((argument) => argument.startsWith("exec bash"))).length;

		for (const name of ["note.txt", "inner.txt"]) {
			assert.equal((await h.call("read", { path: join(root, name) })).text, "attached\n");
			assert.equal(reads(), 0, `${name} went to the guest`);
		}
		for (const path of [join(root, "escape.txt"), join(root, "../attachments-private/secret.txt"), `${root}-private/secret.txt`]) {
			const before = reads();
			writeFileSync(join(h.root, "no-files"), ""); // A guest that lacks the file, like a real one.
			const result = await h.call("read", { path });
			rmSync(join(h.root, "no-files"));
			assert.match(result.text, /^ENOENT/);
			assert.equal(reads(), before + 1, `${path} did not go to the guest`);
		}
		const others: Call[] = [
			{ name: "write", args: { path: join(root, "new.txt"), content: "x" } },
			{ name: "edit", args: { path: join(root, "note.txt"), edits: [{ oldText: "attached", newText: "x" }] } },
			{ name: "bash", args: { command: `cat '${root}/note.txt'` } },
			{ name: "ls", args: { path: root } },
			{ name: "find", args: { path: root, pattern: "note.txt" } },
			{ name: "grep", args: { path: root, pattern: "attached" } },
		];
		for (const { name, args } of others) {
			const before = reads();
			await h.call(name, args);
			assert.ok(reads() > before, `${name} did not go to the guest`);
		}
	});
});

test("grep, find and ls answer like the built-in tools", { skip: !(RG && FD) && "needs rg and fd" }, async () => {
	const long = `needle ${"x".repeat(600)}`;
	const files: Record<string, string> = {
		"a.txt": "one\nneedle 1\nthree\nneedle 2\nlast needle\n",
		"b/c.txt": `needle\r\n${long}\nno newline needle`,
		"b/many.txt": "needle\n".repeat(120),
		"b/.hidden": "Needle.*\n",
		".gitignore": "ignored.txt\n",
		"ignored.txt": "needle\n",
	};
	const calls: Call[] = [
		{ name: "grep", args: { pattern: "needle", path: "a.txt" } },
		{ name: "grep", args: { pattern: "needle", path: "a.txt", context: 2 } },
		{ name: "grep", args: { pattern: "needle", path: "a.txt", context: 1, limit: 2 } },
		{ name: "grep", args: { pattern: "needle", path: "b/c.txt", context: 1 } },
		{ name: "grep", args: { pattern: "needle", path: "b/many.txt" } },
		{ name: "grep", args: { pattern: "NEEDLE.*", ignoreCase: true, literal: true } },
		{ name: "grep", args: { pattern: "needle", glob: "a.*" } },
		{ name: "grep", args: { pattern: "absent" } },
		{ name: "grep", args: { pattern: "(" } },
		{ name: "grep", args: { pattern: "x", path: "missing" } },
		{ name: "find", args: { pattern: "a.txt" } },
		{ name: "find", args: { pattern: "b/*.txt", limit: 5 } },
		{ name: "find", args: { pattern: "ignored.txt" } },
		{ name: "find", args: { pattern: "**/c.txt", limit: 1 } },
		{ name: "find", args: { pattern: "x", path: "missing" } },
		{ name: "ls", args: {} },
		{ name: "ls", args: { limit: 2 } },
		{ name: "ls", args: { path: "a.txt" } },
		{ name: "ls", args: { path: "empty" } },
	];
	const observe = async (options: Options, directory: (h: Harness) => string) => {
		const h = await start(options);
		const target = directory(h);
		for (const [name, content] of Object.entries(files)) {
			mkdirSync(dirname(join(target, name)), { recursive: true });
			writeFileSync(join(target, name), content);
		}
		for (const name of ["canary.txt", "guest.txt"]) rmSync(join(target, name), { force: true });
		mkdirSync(join(target, "empty"));
		symlinkSync("nowhere", join(target, "broken"));
		const results = await h.turn(...calls.map((call) => [call]));
		// ripgrep's own order between files is not stable.
		return JSON.parse(JSON.stringify(results).replaceAll(target, "TARGET")).map((result: ToolResult) => ({
			...result,
			text: result.text.split("\n").sort(),
		}));
	};
	const [stock, guest] = await Promise.all([
		observe({ extension: false, variables: {} }, (h) => h.host),
		observe({}, (h) => h.workspace),
	]);
	assert.equal(stock.length, calls.length);
	for (const [index, call] of calls.entries()) assert.deepEqual(guest[index], stock[index], JSON.stringify(call));
});
