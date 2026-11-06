// Runs NeoPi's OWN `azure` provider (azure-openai-responses) behind its OWN
// auth gateway: each scenario opens a fresh gateway and sends its turns to
// /v1/chat/completions or /v1/responses. NeoPi reads the Azure endpoint,
// API version and deployment map from AZURE_OPENAI_* (the gateway forwards no
// Azure options), so each scenario sets them; NeoProxy carries the same three
// settings per account. The gateway's upstream fetch seam records every
// request (URL, headers, body) and answers with the scripted reply; nothing
// reaches a host.
//
// Writes testdata/neopi_azure_gateway.json.gz.
//
//   cd <neopi-nightly> && env -u AZURE_OPENAI_API_KEY -u AZURE_OPENAI_BASE_URL \
//     -u AZURE_OPENAI_RESOURCE_NAME -u AZURE_OPENAI_API_VERSION -u AZURE_OPENAI_DEPLOYMENT_NAME_MAP \
//     HOME=$(mktemp -d) NEOPI_CHECKOUT=$PWD bun <this file>
import { writeFileSync } from "node:fs";
import { join } from "node:path";

const checkout = process.env.NEOPI_CHECKOUT ?? "/home/shayna/source/github/PsychedelicShayna/neopi-nightly";
const { startAuthGateway } = await import(join(checkout, "packages/ai/src/auth-gateway/index.ts"));
const { AuthStorage } = await import(join(checkout, "packages/ai/src/auth-storage.ts"));
const { getBundledModel } = await import(join(checkout, "packages/catalog/src/models.ts"));

const API_KEY = "azure-gateway-fixture-key";
const PROVIDER = "azure";
const AZURE_ENV = ["AZURE_OPENAI_BASE_URL", "AZURE_OPENAI_RESOURCE_NAME", "AZURE_OPENAI_API_VERSION", "AZURE_OPENAI_DEPLOYMENT_NAME_MAP"];

type Reply = { status: number; events?: any[]; body?: string; contentType?: string };
type Turn = { route: "chat" | "responses"; body: any; replies: Reply[] };
type Scenario = { name: string; turns: Turn[]; env: Record<string, string> };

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
const azureError = (status: number, message: string, code: string | null, param: string | null = null): Reply => ({
	status,
	body: JSON.stringify({ error: { message, type: "invalid_request_error", param, code } }),
});

const MODEL = "gpt-5.5";
const PLAIN = "gpt-4.1";
const user = (content: any) => ({ role: "user", content });
const assistant = (content: any) => ({ role: "assistant", content });
const system = { role: "system", content: "You are terse." };
const chat = (messages: any[], extra: Record<string, unknown> = {}, model = MODEL) => ({ model, messages, stream: true, stream_options: { include_usage: true }, ...extra });
const chatTurn = (messages: any[], replies: Reply[], extra: Record<string, unknown> = {}, model = MODEL): Turn => ({ route: "chat", body: chat(messages, extra, model), replies });
const responsesTurn = (input: any[], replies: Reply[], extra: Record<string, unknown> = {}, model = MODEL): Turn => ({
	route: "responses",
	body: { model, input, stream: true, ...extra },
	replies,
});
const lookup = { type: "function", function: { name: "lookup", description: "Look a thing up.", parameters: { type: "object", properties: { query: { type: "string" } }, required: ["query"] } } };
const responsesLookup = { type: "function", name: "lookup", description: "Look a thing up.", parameters: { type: "object", properties: { query: { type: "string" } }, required: ["query"] } };
const image = "data:image/png;base64,iVBORw0KGgo=";
const toolCall = call("fc_1", "call_1", "lookup", '{"query":"x"}');
const r1 = [{ role: "user", content: [{ type: "input_text", text: "First question?" }] }];
const h1 = [system, user("First question?")];
const chatToolHistory = [
	...h1,
	{ role: "assistant", content: null, tool_calls: [{ id: "call_1", type: "function", function: { name: "lookup", arguments: '{"query":"x"}' } }] },
	{ role: "tool", tool_call_id: "call_1", content: "found" },
];

const RESOURCE = { AZURE_OPENAI_RESOURCE_NAME: "contoso" };
const one = (name: string, turn: Turn, env: Record<string, string> = RESOURCE): Scenario => ({ name, env, turns: [turn] });

const scenarios: Scenario[] = [
	// Endpoint, API version and deployment resolution.
	one("endpoint-resource-name", chatTurn(h1, [hello(1)])),
	one("endpoint-base-url-trailing-slash", chatTurn(h1, [hello(1)]), { AZURE_OPENAI_BASE_URL: "https://gateway.example.com/azure/openai/v1//" }),
	one("endpoint-base-url-wins-over-resource", chatTurn(h1, [hello(1)]), { ...RESOURCE, AZURE_OPENAI_BASE_URL: "https://contoso-eu.cognitiveservices.azure.com/openai/v1" }),
	one("endpoint-api-version", chatTurn(h1, [hello(1)]), { ...RESOURCE, AZURE_OPENAI_API_VERSION: "2025-04-01-preview" }),
	one("endpoint-deployment-map", chatTurn(h1, [hello(1)]), { ...RESOURCE, AZURE_OPENAI_DEPLOYMENT_NAME_MAP: " gpt-4.1 = legacy-41 ,broken,=nameless, gpt-5.5=prod-gpt55,gpt-5.5=prod-gpt55-v2 " }),
	one("endpoint-deployment-map-other-model", chatTurn(h1, [hello(1)], {}, PLAIN), { ...RESOURCE, AZURE_OPENAI_DEPLOYMENT_NAME_MAP: "gpt-4.1=legacy-41" }),
	// Chat route body shaping.
	one("chat-reasoning-system-developer", chatTurn(h1, [hello(1)])),
	one("chat-plain-system-sampling", chatTurn(h1, [hello(1)], { temperature: 0.2, top_p: 0.9, max_tokens: 99 }, PLAIN)),
	one("chat-reasoning-sampling-dropped", chatTurn(h1, [hello(1)], { temperature: 0.2, top_p: 0.9, max_completion_tokens: 900000 })),
	one("chat-effort-minimal", chatTurn(h1, [hello(1)], { reasoning_effort: "minimal" })),
	one("chat-effort-high", chatTurn(h1, [hello(1)], { reasoning_effort: "high" })),
	one("chat-effort-xhigh", chatTurn(h1, [hello(1)], { reasoning_effort: "xhigh" })),
	one("chat-effort-none", chatTurn(h1, [hello(1)], { reasoning_effort: "none" })),
	one("chat-o4-mini-high", chatTurn(h1, [hello(1)], { reasoning_effort: "high" }, "o4-mini")),
	one("chat-codex-mini", chatTurn(h1, [hello(1)], {}, "codex-mini")),
	one("chat-gpt-5.1-chat", chatTurn(h1, [hello(1)], { reasoning_effort: "low" }, "gpt-5.1-chat")),
	one("chat-service-tier", chatTurn(h1, [hello(1)], { service_tier: "priority" })),
	one("chat-prompt-cache-key", chatTurn(h1, [hello(1)], { prompt_cache_key: "conv-A" })),
	one("chat-tools-auto", chatTurn(h1, [respond("resp_1", toolCall)], { tools: [lookup], tool_choice: "auto" })),
	one("chat-tools-required", chatTurn(h1, [respond("resp_1", toolCall)], { tools: [lookup], tool_choice: "required" })),
	one("chat-tools-none", chatTurn(h1, [hello(1)], { tools: [lookup], tool_choice: "none" })),
	one("chat-tools-named", chatTurn(h1, [respond("resp_1", toolCall)], { tools: [lookup], tool_choice: { type: "function", function: { name: "lookup" } } })),
	one("chat-tools-named-missing", chatTurn(h1, [hello(1)], { tools: [lookup], tool_choice: { type: "function", function: { name: "other" } } })),
	one("chat-tool-round", chatTurn(chatToolHistory, [hello(2)], { tools: [lookup] })),
	one("chat-image", chatTurn([system, user([{ type: "text", text: "What is this?" }, { type: "image_url", image_url: { url: image } }])], [hello(1)])),
	one("chat-plain-image", chatTurn([user([{ type: "text", text: "What is this?" }, { type: "image_url", image_url: { url: image } }])], [hello(1)], {}, PLAIN)),
	one("chat-history", chatTurn([...h1, assistant("Answer 1."), user("Second question?")], [hello(2)])),
	one("chat-nonstream", { route: "chat", body: { model: MODEL, messages: h1 }, replies: [hello(1)] }),
	one("chat-reasoning-output", chatTurn(h1, [respond("resp_1", reasoning("rs_1", "Thinking it over.", "enc_1"), message("msg_1", "Answer 1."))])),
	// Responses route body shaping.
	one("responses-instructions", responsesTurn(r1, [hello(1)], { instructions: "You are terse." })),
	one("responses-plain-instructions", responsesTurn(r1, [hello(1)], { instructions: "You are terse.", temperature: 0.3 }, PLAIN)),
	one("responses-store-previous-dropped", responsesTurn(r1, [hello(1)], { store: true, previous_response_id: "resp_client", prompt_cache_key: "conv-RS" })),
	one("responses-summary-none", responsesTurn(r1, [hello(1)], { reasoning: { effort: "high", summary: "none" } })),
	one("responses-summary-detailed", responsesTurn(r1, [hello(1)], { reasoning: { effort: "medium", summary: "detailed" } })),
	one("responses-max-output-clamp", responsesTurn(r1, [hello(1)], { max_output_tokens: 900000 })),
	one("responses-text-verbosity", responsesTurn(r1, [hello(1)], { text: { verbosity: "low" } })),
	one("responses-service-tier-flex", responsesTurn(r1, [hello(1)], { service_tier: "flex" })),
	one("responses-include", responsesTurn(r1, [hello(1)], { include: ["reasoning.encrypted_content", "reasoning.encrypted_content"] })),
	one(
		"responses-reasoning-tool-replay",
		responsesTurn(
			[...r1, reasoning("rs_1", "Thinking.", "enc_1"), toolCall, { type: "function_call_output", call_id: "call_1", output: "found" }],
			[hello(2)],
			{ tools: [responsesLookup], include: ["reasoning.encrypted_content"], reasoning: { effort: "high" } },
		),
	),
	one("responses-assistant-echo", responsesTurn([...r1, message("msg_1", "Answer 1."), { role: "user", content: [{ type: "input_text", text: "Second question?" }] }], [hello(2)])),
	one("responses-developer-message", responsesTurn([{ role: "developer", content: "Be brief." }, ...r1], [hello(1)])),
	one("responses-image-original", responsesTurn([{ role: "user", content: [{ type: "input_text", text: "Describe." }, { type: "input_image", detail: "original", image_url: image }] }], [hello(1)])),
	one("responses-tools-strict-true", responsesTurn(r1, [respond("resp_1", toolCall)], { tools: [{ ...responsesLookup, strict: true }], tool_choice: "required" })),
	// Failures.
	one("error-400", chatTurn(h1, [azureError(400, "Unsupported value: 'temperature'.", "unsupported_value", "temperature")])),
	one("error-429-then-success", chatTurn(h1, [{ status: 429, body: JSON.stringify({ error: { message: "Rate limit reached.", code: "429" } }) }, hello(1)])),
	one("error-500-then-success", chatTurn(h1, [{ status: 500, body: JSON.stringify({ error: { message: "Internal error." } }) }, hello(1)])),
	one(
		"error-effort-fallback",
		chatTurn(h1, [azureError(400, "Unsupported value: 'xhigh' is not supported with this model. Supported values are: 'low', 'medium', and 'high'.", "unsupported_value", "reasoning.effort"), hello(1)], { reasoning_effort: "xhigh" }),
	),
];

const results: any[] = [];
for (const scenario of scenarios) {
	const saved: Record<string, string | undefined> = {};
	for (const k of AZURE_ENV) {
		saved[k] = process.env[k];
		delete process.env[k];
	}
	for (const [k, v] of Object.entries(scenario.env)) process.env[k] = v;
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
	results.push({ name: scenario.name, env: scenario.env, turns });
}

const out = join(import.meta.dir, "neopi_azure_gateway.json.gz");
writeFileSync(out, Bun.gzipSync(JSON.stringify({
	source: "NeoPi OWN auth-gateway (/v1/chat/completions, /v1/responses) → azure-openai-responses over bundled azure rows, AZURE_OPENAI_* per scenario, scripted SSE upstream",
	apiKey: API_KEY,
	results,
})));
console.log(`wrote ${results.length} scenarios to ${out}`);
