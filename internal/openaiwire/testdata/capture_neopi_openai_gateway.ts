// Runs NeoPi's OWN first-party `openai` provider behind its OWN auth gateway,
// several turns per scenario through ONE gateway instance, so the gateway's
// server-owned session store (auth-gateway/session-state.ts) and the
// openai-responses `previous_response_id` chain it carries are exercised the
// way a long-lived proxy sees them. Each scenario opens a fresh gateway; its
// turns go to /v1/chat/completions or /v1/responses in order. The gateway's
// upstream fetch seam records every Responses request (URL, headers, body)
// and answers with the scripted reply; nothing reaches a host.
//
// Writes testdata/neopi_openai_gateway.json.gz.
//
//   cd <neopi-nightly> && env -u OPENAI_API_KEY -u PI_OPENAI_STATEFUL \
//     HOME=$(mktemp -d) NEOPI_CHECKOUT=$PWD bun <this file>
import { writeFileSync } from "node:fs";
import { join } from "node:path";

const checkout = process.env.NEOPI_CHECKOUT ?? "/home/shayna/source/github/PsychedelicShayna/neopi-nightly";
const { startAuthGateway } = await import(join(checkout, "packages/ai/src/auth-gateway/index.ts"));
const { AuthStorage } = await import(join(checkout, "packages/ai/src/auth-storage.ts"));
const { getBundledModel } = await import(join(checkout, "packages/catalog/src/models.ts"));

const API_KEY = "sk-openai-gateway-fixture";
const PROVIDER = "openai";

type Reply = { status: number; events?: any[]; body?: string; contentType?: string };
type Turn = { route: "chat" | "responses"; body: any; replies: Reply[] };
type Scenario = { name: string; turns: Turn[]; env?: Record<string, string> };

let replies: Reply[] = [];
let upstream: any[] = [];
const fetchSeam = async (input: any, init?: any) => {
	const request = input instanceof Request ? input : new Request(String(input), init);
	const headers: Record<string, string> = {};
	request.headers.forEach((value, key) => {
		headers[key] = value;
	});
	upstream.push({ method: request.method, url: request.url, headers, body: await request.text() });
	const reply = replies.shift();
	if (!reply) return new Response("no scripted reply", { status: 599 });
	if (reply.events) {
		const sse = reply.events.map(event => `event: ${event.type}\ndata: ${JSON.stringify(event)}\n\n`).join("");
		return new Response(sse, { status: reply.status, headers: { "content-type": "text/event-stream" } });
	}
	return new Response(reply.body ?? "", { status: reply.status, headers: { "content-type": reply.contentType ?? "application/json" } });
};

// Output items the scripted upstream returns.
const message = (id: string, text: string) => ({ id, type: "message", role: "assistant", status: "completed", content: [{ type: "output_text", text, annotations: [] }] });
const call = (id: string, callId: string, name: string, args: string) => ({ id, type: "function_call", call_id: callId, name, arguments: args, status: "completed" });
const reasoning = (id: string, summary: string, encrypted: string) => ({ id, type: "reasoning", summary: [{ type: "summary_text", text: summary }], encrypted_content: encrypted });

// A complete streamed response carrying `items`, with the per-item lifecycle
// events NeoPi's stream mapper consumes.
const respond = (id: string, ...items: any[]): Reply => {
	const events: any[] = [{ type: "response.created", response: { id, status: "in_progress", output: [] } }];
	items.forEach((item, index) => {
		if (item.type === "message") {
			const text = item.content[0].text;
			events.push(
				{ type: "response.output_item.added", output_index: index, item: { ...item, status: "in_progress", content: [] } },
				{ type: "response.content_part.added", item_id: item.id, output_index: index, content_index: 0, part: { type: "output_text", text: "", annotations: [] } },
				{ type: "response.output_text.delta", item_id: item.id, output_index: index, content_index: 0, delta: text },
				{ type: "response.output_text.done", item_id: item.id, output_index: index, content_index: 0, text },
			);
		} else if (item.type === "function_call") {
			events.push(
				{ type: "response.output_item.added", output_index: index, item: { ...item, status: "in_progress", arguments: "" } },
				{ type: "response.function_call_arguments.delta", item_id: item.id, output_index: index, delta: item.arguments },
				{ type: "response.function_call_arguments.done", item_id: item.id, output_index: index, arguments: item.arguments },
			);
		} else if (item.type === "reasoning") {
			events.push(
				{ type: "response.output_item.added", output_index: index, item: { ...item, summary: [] } },
				{ type: "response.reasoning_summary_text.delta", item_id: item.id, output_index: index, summary_index: 0, delta: item.summary[0].text },
				{ type: "response.reasoning_summary_text.done", item_id: item.id, output_index: index, summary_index: 0, text: item.summary[0].text },
			);
		}
		events.push({ type: "response.output_item.done", output_index: index, item });
	});
	events.push({ type: "response.completed", response: { id, status: "completed", output: items, usage: { input_tokens: 12, output_tokens: 4, total_tokens: 16 } } });
	return { status: 200, events };
};
const hello = (n: number, text = `Answer ${n}.`) => respond(`resp_${n}`, message(`msg_${n}`, text));
const openaiError = (status: number, message: string, code: string | null, param: string | null = "previous_response_id"): Reply => ({
	status,
	body: JSON.stringify({ error: { message, type: "invalid_request_error", param, code } }),
});
const stale = (id: string) => openaiError(400, `Previous response with id '${id}' not found.`, "previous_response_not_found");
const zdr = (id: string) => openaiError(400, `Previous response with id '${id}' cannot be used because your organization has Zero Data Retention enabled.`, null);
const blocked = openaiError(400, "Invalid prompt: your prompt was flagged as potentially violating our usage policy.", "invalid_prompt", null);

// Client bodies.
const MODEL = "gpt-5.5";
const PLAIN = "gpt-4.1";
const user = (content: any) => ({ role: "user", content });
const assistant = (content: any) => ({ role: "assistant", content });
const system = { role: "system", content: "You are terse." };
const chat = (messages: any[], extra: Record<string, unknown> = {}, model = MODEL) => ({ model, messages, stream: true, stream_options: { include_usage: true }, ...extra });
const chatTurn = (messages: any[], replies: Reply[], extra: Record<string, unknown> = {}, model = MODEL): Turn => ({ route: "chat", body: chat(messages, extra, model), replies });
const responsesTurn = (input: any[], replies: Reply[], extra: Record<string, unknown> = {}, model = MODEL): Turn => ({
	route: "responses",
	body: { model, input, stream: true, instructions: "You are terse.", ...extra },
	replies,
});
const lookup = { type: "function", function: { name: "lookup", description: "Look a thing up.", parameters: { type: "object", properties: { query: { type: "string" } }, required: ["query"] } } };
const responsesLookup = { type: "function", name: "lookup", description: "Look a thing up.", parameters: { type: "object", properties: { query: { type: "string" } }, required: ["query"] } };
const image = "data:image/png;base64,iVBORw0KGgo=";

// Growing chat history: turn n's request carries every earlier exchange.
const h1 = [system, user("First question?")];
const h2 = [...h1, assistant("Answer 1."), user("Second question?")];
const h3 = [...h2, assistant("Answer 2."), user("Third question?")];
const h4 = [...h3, assistant("Answer 3."), user("Fourth question?")];
const h5 = [...h4, assistant("Answer 4."), user("Fifth question?")];

// Responses-route input: client echoes the native output items back.
const r1 = [{ role: "user", content: [{ type: "input_text", text: "First question?" }] }];
const r2 = [...r1, message("msg_1", "Answer 1."), { role: "user", content: [{ type: "input_text", text: "Second question?" }] }];
const r3 = [...r2, message("msg_2", "Answer 2."), { role: "user", content: [{ type: "input_text", text: "Third question?" }] }];

const toolCall = call("fc_1", "call_1", "lookup", '{"query":"x"}');
const chatToolHistory = [
	...h1,
	{ role: "assistant", content: null, tool_calls: [{ id: "call_1", type: "function", function: { name: "lookup", arguments: '{"query":"x"}' } }] },
	{ role: "tool", tool_call_id: "call_1", content: "found" },
];

const scenarios: Scenario[] = [
	// Derived key (no prompt_cache_key): turn 2 and 3 chain onto the prior response.
	{ name: "chat-chain-derived", turns: [chatTurn(h1, [hello(1)]), chatTurn(h2, [hello(2)]), chatTurn(h3, [hello(3)])] },
	// Explicit client key on every turn.
	{
		name: "chat-chain-explicit-key",
		turns: [
			chatTurn(h1, [hello(1)], { prompt_cache_key: "conv-A" }),
			chatTurn(h2, [hello(2)], { prompt_cache_key: "conv-A" }),
			chatTurn(h3, [hello(3)], { prompt_cache_key: "conv-A" }),
		],
	},
	// Two explicit keys interleaved never cross.
	{
		name: "chat-explicit-keys-isolated",
		turns: [
			chatTurn(h1, [hello(1)], { prompt_cache_key: "conv-A" }),
			chatTurn(h1, [hello(1)], { prompt_cache_key: "conv-B" }),
			chatTurn(h2, [hello(2)], { prompt_cache_key: "conv-A" }),
			chatTurn(h2, [hello(2)], { prompt_cache_key: "conv-B" }),
		],
	},
	// Two derived branches off one ancestor: the first keeps it, the second starts clean.
	{
		name: "chat-branches",
		turns: [
			chatTurn(h1, [hello(1)]),
			chatTurn(h2, [hello(2)]),
			chatTurn([...h1, assistant("Answer 1."), user("Other branch?")], [hello(5)]),
			chatTurn(h3, [hello(3)]),
		],
	},
	// Edited history breaks the chain: full replay.
	{
		name: "chat-history-edited",
		turns: [chatTurn(h1, [hello(1)], { prompt_cache_key: "conv-E" }), chatTurn([system, user("First question, edited?"), assistant("Answer 1."), user("Second question?")], [hello(2)], { prompt_cache_key: "conv-E" })],
	},
	// Changed sampling / reasoning controls break the chain.
	{
		name: "chat-options-changed",
		turns: [
			chatTurn(h1, [hello(1)], { prompt_cache_key: "conv-O" }),
			chatTurn(h2, [hello(2)], { prompt_cache_key: "conv-O", reasoning_effort: "high" }),
			chatTurn(h3, [hello(3)], { prompt_cache_key: "conv-O", reasoning_effort: "high" }),
		],
	},
	// Non-reasoning model with temperature.
	{ name: "chat-chain-plain-model", turns: [chatTurn(h1, [hello(1)], { temperature: 0.2 }, PLAIN), chatTurn(h2, [hello(2)], { temperature: 0.2 }, PLAIN)] },
	// Tool call, then the tool result as the delta.
	{
		name: "chat-tool-round",
		turns: [
			chatTurn(h1, [respond("resp_1", toolCall)], { tools: [lookup], prompt_cache_key: "conv-T" }),
			chatTurn(chatToolHistory, [hello(2)], { tools: [lookup], prompt_cache_key: "conv-T" }),
		],
	},
	// Reasoning output the chat client cannot echo back.
	{
		name: "chat-reasoning-output",
		turns: [
			chatTurn(h1, [respond("resp_1", reasoning("rs_1", "Thinking it over.", "enc_1"), message("msg_1", "Answer 1."))], { prompt_cache_key: "conv-R" }),
			chatTurn(h2, [hello(2)], { prompt_cache_key: "conv-R" }),
			chatTurn(h3, [hello(3)], { prompt_cache_key: "conv-R" }),
		],
	},
	// Image in the follow-up.
	{
		name: "chat-image-delta",
		turns: [
			chatTurn(h1, [hello(1)], { prompt_cache_key: "conv-I" }),
			chatTurn([...h1, assistant("Answer 1."), user([{ type: "text", text: "What is this?" }, { type: "image_url", image_url: { url: image } }])], [hello(2)], { prompt_cache_key: "conv-I" }),
		],
	},
	// Client-supplied previous_response_id is dropped.
	{ name: "chat-client-previous-id", turns: [chatTurn(h1, [hello(1)], { previous_response_id: "resp_client" })] },
	// Stale baseline: one full-history retry that keeps storing, then the chain resumes.
	{
		name: "chat-stale-retry",
		turns: [chatTurn(h1, [hello(1)], { prompt_cache_key: "conv-S" }), chatTurn(h2, [stale("resp_1"), hello(2)], { prompt_cache_key: "conv-S" }), chatTurn(h3, [hello(3)], { prompt_cache_key: "conv-S" })],
	},
	// Three consecutive stale baselines disable chaining for the session.
	{
		name: "chat-stale-breaker",
		turns: [
			chatTurn(h1, [hello(1)], { prompt_cache_key: "conv-K" }),
			chatTurn(h2, [stale("resp_1"), hello(2)], { prompt_cache_key: "conv-K" }),
			chatTurn(h3, [stale("resp_2"), hello(3)], { prompt_cache_key: "conv-K" }),
			chatTurn(h4, [stale("resp_3"), hello(4)], { prompt_cache_key: "conv-K" }),
			chatTurn(h5, [hello(5)], { prompt_cache_key: "conv-K" }),
		],
	},
	// A chained success resets the stale counter.
	{
		name: "chat-stale-counter-reset",
		turns: [
			chatTurn(h1, [hello(1)], { prompt_cache_key: "conv-C" }),
			chatTurn(h2, [stale("resp_1"), hello(2)], { prompt_cache_key: "conv-C" }),
			chatTurn(h3, [hello(3)], { prompt_cache_key: "conv-C" }),
			chatTurn(h4, [stale("resp_3"), hello(4)], { prompt_cache_key: "conv-C" }),
			chatTurn(h5, [stale("resp_4"), hello(5)], { prompt_cache_key: "conv-C" }),
		],
	},
	// Zero Data Retention: retry with store:false and never chain again.
	{
		name: "chat-zdr",
		turns: [chatTurn(h1, [hello(1)], { prompt_cache_key: "conv-Z" }), chatTurn(h2, [zdr("resp_1"), hello(2)], { prompt_cache_key: "conv-Z" }), chatTurn(h3, [hello(3)], { prompt_cache_key: "conv-Z" })],
	},
	// invalid_prompt on a chained turn also falls back to a full replay.
	{
		name: "chat-invalid-prompt",
		turns: [chatTurn(h1, [hello(1)], { prompt_cache_key: "conv-P" }), chatTurn(h2, [blocked, hello(2)], { prompt_cache_key: "conv-P" }), chatTurn(h3, [hello(3)], { prompt_cache_key: "conv-P" })],
	},
	// invalid_prompt on an unchained turn is just an error.
	{ name: "chat-invalid-prompt-unchained", turns: [chatTurn(h1, [blocked])] },
	// An unrelated upstream error on a chained turn surfaces and clears the baseline.
	{
		name: "chat-error-clears-baseline",
		turns: [
			chatTurn(h1, [hello(1)], { prompt_cache_key: "conv-X" }),
			chatTurn(h2, [openaiError(400, "Unsupported value: 'temperature'.", "unsupported_value", "temperature")], { prompt_cache_key: "conv-X" }),
			chatTurn(h2, [hello(2)], { prompt_cache_key: "conv-X" }),
			chatTurn(h3, [hello(3)], { prompt_cache_key: "conv-X" }),
		],
	},
	// Hidden-empty success: no replayable item, next turn replays in full.
	{
		name: "chat-empty-output",
		turns: [chatTurn(h1, [respond("resp_1")], { prompt_cache_key: "conv-N" }), chatTurn([...h1, assistant(""), user("Second question?")], [hello(2)], { prompt_cache_key: "conv-N" })],
	},
	// Non-streaming client.
	{
		name: "chat-nonstream",
		turns: [
			{ route: "chat", body: { model: MODEL, messages: h1, prompt_cache_key: "conv-NS" }, replies: [hello(1)] },
			{ route: "chat", body: { model: MODEL, messages: h2, prompt_cache_key: "conv-NS" }, replies: [hello(2)] },
		],
	},
	// PI_OPENAI_STATEFUL=0 turns chaining off.
	{ name: "chat-stateful-off", env: { PI_OPENAI_STATEFUL: "0" }, turns: [chatTurn(h1, [hello(1)]), chatTurn(h2, [hello(2)])] },
	// Responses route, derived key, client echoes native output items.
	{ name: "responses-chain-derived", turns: [responsesTurn(r1, [hello(1)]), responsesTurn(r2, [hello(2)]), responsesTurn(r3, [hello(3)])] },
	// Responses route with prompt_cache_key and store/previous_response_id the gateway drops.
	{
		name: "responses-chain-explicit",
		turns: [
			responsesTurn(r1, [hello(1)], { prompt_cache_key: "conv-RS", store: false }),
			responsesTurn(r2, [hello(2)], { prompt_cache_key: "conv-RS", store: false, previous_response_id: "resp_1" }),
		],
	},
	// Responses route reasoning + tool round with encrypted reasoning echoed back.
	{
		name: "responses-reasoning-tool",
		turns: [
			responsesTurn(r1, [respond("resp_1", reasoning("rs_1", "Thinking.", "enc_1"), toolCall)], { tools: [responsesLookup], prompt_cache_key: "conv-RT", include: ["reasoning.encrypted_content"] }),
			responsesTurn(
				[...r1, reasoning("rs_1", "Thinking.", "enc_1"), toolCall, { type: "function_call_output", call_id: "call_1", output: "found" }],
				[hello(2)],
				{ tools: [responsesLookup], prompt_cache_key: "conv-RT", include: ["reasoning.encrypted_content"] },
			),
		],
	},
];

const results: any[] = [];
for (const scenario of scenarios) {
	const saved: Record<string, string | undefined> = {};
	for (const [k, v] of Object.entries(scenario.env ?? {})) {
		saved[k] = process.env[k];
		process.env[k] = v;
	}
	const storage = await AuthStorage.create(":memory:", { usageProviderResolver: () => undefined });
	storage.keys.setRuntime(PROVIDER, API_KEY);
	const gateway = startAuthGateway({
		bind: "127.0.0.1:0",
		bearerTokens: ["gateway-token"],
		storage,
		resolveModel: (id: string) => {
			const bare = id.startsWith(`${PROVIDER}/`) ? id.slice(PROVIDER.length + 1) : id;
			return getBundledModel(PROVIDER, bare);
		},
		fetch: fetchSeam,
		version: "capture",
	});
	const turns: any[] = [];
	try {
		for (const turn of scenario.turns) {
			replies = [...turn.replies];
			upstream = [];
			const path = turn.route === "chat" ? "/v1/chat/completions" : "/v1/responses";
			const response = await fetch(`${gateway.url}${path}`, {
				method: "POST",
				headers: { Authorization: "Bearer gateway-token", "Content-Type": "application/json" },
				body: JSON.stringify(turn.body),
			});
			const reply = await response.text();
			turns.push({ route: turn.route, body: JSON.stringify(turn.body), replies: turn.replies, upstream, status: response.status, reply, unusedReplies: replies.length });
		}
	} finally {
		await gateway.close();
		storage.close();
		for (const [k, v] of Object.entries(saved)) {
			if (v === undefined) delete process.env[k];
			else process.env[k] = v;
		}
	}
	results.push({ name: scenario.name, ...(scenario.env ? { env: scenario.env } : {}), turns });
}

const out = join(import.meta.dir, "neopi_openai_gateway.json.gz");
writeFileSync(out, Bun.gzipSync(JSON.stringify({
	source: "NeoPi OWN auth-gateway (/v1/chat/completions, /v1/responses) → openai-responses over bundled openai rows, multi-turn per gateway instance, scripted SSE upstream",
	apiKey: API_KEY,
	results,
})));
console.log(`wrote ${results.length} scenarios to ${out}`);
