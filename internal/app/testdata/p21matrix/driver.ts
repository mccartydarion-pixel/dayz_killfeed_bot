// Test-only. Phase 2.1, section 10 "Compatibility and product coverage": the website's own code
// (typed client lib/saas/server.ts, server actions lib/saas/actions.ts, the readers of the changed
// contracts) run against a Champion bot API that a local Go integration test started on this
// machine. It is started by internal/app/p21_matrix_web_integration_test.go with its working
// directory set to a website checkout (candidate or baseline) that has its dependencies installed;
// that test owns the bot, its disposable database and every change of state.
//
// Only Next's request plumbing is replaced (session, cookie jar, cache hooks), exactly as the
// website's own lib/saas/testing/loopbackCheckout.ts does. `fetch` is the real one and is fenced:
// any address that is not 127.0.0.1 throws.
//
// One JSON command per line on stdin, one "P21_OUT <json>" line per command on stdout. A feature
// the website checkout does not have (the baseline has no route repair) is reported as absent,
// never guessed.
import Module from "node:module";
import { createInterface } from "node:readline";
import { join } from "node:path";

const need = (name: string): string => { const value = process.env[name]; if (!value) throw new Error(`${name} is not set: this script is started by the bot's integration test`); return value; };
const BOT = need("P21_BOT_URL");
const SITE = process.cwd();
const loopback = (address: string) => { const url = new URL(address); return url.protocol === "http:" && url.hostname === "127.0.0.1"; };
if (!loopback(BOT)) throw new Error("this script only talks to 127.0.0.1");

// --- the fence, and a record of what the website sent ---------------------------------------------
const realFetch = globalThis.fetch;
let sent: string[] = [];
globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
  const url = new URL(String(input instanceof Request ? input.url : input));
  if (!loopback(url.href)) throw new Error(`refused: ${url.origin} is not this machine`);
  const method = (init?.method ?? "GET").toUpperCase();
  const response = await realFetch(input, init);
  // Ids are replaced so the record reads the same in every run.
  sent.push(`${method} ${url.pathname.replace(/\/\d+(?=\/|$)/g, "/<id>")} -> ${response.status}`);
  return response;
}) as typeof fetch;

// --- Next's plumbing -------------------------------------------------------------------------------
interface Who { actor: string | null; platformOwner?: boolean }
let who: Who = { actor: null };
let jar: Record<string, string> = {};
const STUBS: Record<string, unknown> = {
  "server-only": {},
  "next/headers": { cookies: async () => ({
    get: (name: string) => (name in jar ? { name, value: jar[name] } : undefined),
    set: (name: string, value: string, options?: { maxAge?: number }) => { if (value === "" || options?.maxAge === 0) delete jar[name]; else jar[name] = value; },
    delete: (name: string) => { delete jar[name]; },
  }), headers: async () => new Headers() },
  "next/cache": { revalidatePath: () => {}, revalidateTag: () => {}, unstable_cache: (fn: unknown) => fn },
  "@/auth": { auth: async () => (who.actor ? { user: { discordId: who.actor, discordUsername: "p21-matrix", discordGlobalName: null, discordAvatar: null, name: "P21 Matrix", discordGuilds: [], platformOwner: who.platformOwner === true, isAdmin: who.platformOwner === true } } : null) },
};
type Loader = (request: string, parent: unknown, isMain: boolean) => unknown;
const host = Module as unknown as { _load: Loader };
const originalLoad = host._load;
host._load = function load(request, parent, isMain) { return request in STUBS ? STUBS[request] : originalLoad.call(this, request, parent, isMain); };

process.env.CHAMPION_SAAS_DATA_MODE = "api";
process.env.CHAMPION_SAAS_API_URL = BOT;
process.env.CHAMPION_SAAS_API_SECRET = "test-secret";

// The website's own modules, by path inside the checkout this process runs in.
const load = Module.createRequire(join(SITE, "package.json"));
const site = async <T,>(path: string): Promise<T> => load(join(SITE, path)) as T;
const optional = async <T,>(path: string): Promise<T | null> => { try { return await site<T>(path); } catch (error) { if ((error as { code?: string }).code === "MODULE_NOT_FOUND" || (error as { code?: string }).code === "ERR_MODULE_NOT_FOUND") return null; throw error; } };

type Json = Record<string, unknown>;
type AnyFn = (...args: unknown[]) => unknown;
const fail = (error: unknown): Json => {
  const e = error as { name?: string; status?: unknown; code?: unknown; message?: unknown };
  return { threw: true, name: e?.name ?? null, status: e?.status ?? null, code: e?.code ?? null, message: typeof e?.message === "string" ? e.message : String(error) };
};
const routeLabel = (key: string) => key;

// A previewed repair is kept here, as the page keeps it, and confirmed by its handle. The token
// itself never leaves this process.
const plans: Record<string, Json> = {};

async function run(command: Json): Promise<Json> {
  const installation = Number(command.installation ?? 0);
  const server = await site<{ getSaaSClient: () => Promise<Record<string, AnyFn>> }>("lib/saas/server");
  switch (command.op) {
    case "features": {
      const client = await server.getSaaSClient();
      const actions = await site<Record<string, unknown>>("lib/saas/actions");
      const faults = await optional<Record<string, unknown>>("lib/saas/routeFaults");
      const admin = await site<{ adminBackend: Record<string, unknown> }>("lib/admin/backend");
      return {
        clientRepairChannelRoute: typeof client.repairChannelRoute === "function",
        actionRepairChampionChannelRoute: typeof actions.repairChampionChannelRoute === "function",
        routeFaultsModule: faults !== null,
        clientFindMyShopPurchaseByKey: typeof client.findMyShopPurchaseByKey === "function",
        clientGetShopEligibility: typeof client.getShopEligibility === "function",
        actionOpenShopOrder: typeof actions.openShopOrder === "function",
        adminHealthFull: typeof admin.adminBackend.healthFull === "function",
      };
    }
    case "layout": {
      const client = await server.getSaaSClient();
      const view = await client.getChannelLayout(installation) as Json;
      const faults = await optional<{ routeFaultSummary?: AnyFn; routeFaultView?: AnyFn }>("lib/saas/routeFaults");
      const report = view.routeFaults as { faults?: Json[]; unreadable?: number } | undefined;
      return {
        source: view.source, keys: Object.keys(view).sort(), routes: Object.keys((view.routes ?? {}) as Json).sort(), destinations: Array.isArray(view.destinations) ? view.destinations.length : null,
        routeFaultsKept: "routeFaults" in view,
        faults: report?.faults?.map((fault) => ({ routeKey: fault.routeKey, class: fault.class, reason: fault.reason, permittedAction: fault.permittedAction, sharedWith: fault.sharedWith ?? null, attempts: fault.attempts ?? null, hasSince: Boolean(fault.since), hasLastAttemptAt: Boolean(fault.lastAttemptAt), hasNextRetryAt: Boolean(fault.nextRetryAt) })) ?? null,
        unreadable: report?.unreadable ?? null,
        summary: report && faults?.routeFaultSummary ? faults.routeFaultSummary(report) : null,
        cards: report?.faults && faults?.routeFaultView ? report.faults.map((fault) => { const card = faults.routeFaultView!(fault, { now: Date.now(), routeLabel, channelName: () => undefined }) as Json; return { title: card.title ?? null, repair: card.repair ?? null }; }) : null,
      };
    }
    case "repairPreview": {
      const faults = await optional<{ previewRouteRepair: AnyFn; routeRepairPreview: AnyFn }>("lib/saas/routeFaults");
      const actions = await site<Record<string, AnyFn>>("lib/saas/actions");
      if (!faults || typeof actions.repairChampionChannelRoute !== "function") return { absent: true };
      const send = (request: unknown) => actions.repairChampionChannelRoute(installation, request);
      const step = await faults.previewRouteRepair(send, { routeKey: command.routeKey, channelId: command.channelId }) as { phase: string; plan?: Json; message?: string; again?: boolean };
      if (step.phase !== "PREVIEW" || !step.plan) return { phase: step.phase, message: step.message ?? null, again: step.again ?? null };
      plans[String(command.handle)] = step.plan;
      const words = faults.routeRepairPreview(step.plan, routeLabel) as Json;
      const { confirmToken, ...plan } = step.plan;
      return { phase: step.phase, plan: { ...plan, hasConfirmToken: Boolean(confirmToken), hasExpiresAt: Boolean(step.plan.expiresAt), expiresAt: undefined }, canConfirm: words.canConfirm, change: words.change, blockers: words.blockers, warnings: words.warnings, shared: words.shared, missingPermissions: words.missingPermissions };
    }
    case "repairConfirm": {
      const faults = await optional<{ confirmRouteRepair: AnyFn; routeRepairOutcome: AnyFn }>("lib/saas/routeFaults");
      const actions = await site<Record<string, AnyFn>>("lib/saas/actions");
      if (!faults || typeof actions.repairChampionChannelRoute !== "function") return { absent: true };
      const plan = plans[String(command.handle)];
      if (!plan) return { noPlan: true };
      const send = (request: unknown) => actions.repairChampionChannelRoute(installation, request);
      const step = await faults.confirmRouteRepair(send, plan) as { phase: string; plan?: Json; message?: string; again?: boolean };
      if (step.phase !== "APPLIED" || !step.plan) return { phase: step.phase, message: step.message ?? null, again: step.again ?? null };
      return { phase: step.phase, applied: step.plan.applied, action: step.plan.action, newChannelId: step.plan.newChannelId, refresh: step.plan.refresh ?? null, faultStanding: step.plan.faultStanding ?? null, outcome: faults.routeRepairOutcome(step.plan, routeLabel) };
    }
    case "status": {
      const client = await server.getSaaSClient();
      const status = await client.getClientAdminServerStatus(installation) as Json | null;
      const health = await site<{ deliveryHealthView: AnyFn }>("lib/saas/deliveryHealth");
      const pick = (block: unknown) => { const b = (block ?? null) as Json | null; return b ? Object.fromEntries(["state", "mode", "pending", "uncertain", "memoryOnly", "held", "heldReason", "unresolved", "oldestUnresolvedAt", "oldestPendingAt", "journal", "evidence", "holdup", "unknownOutcomes", "recovered", "countersSince", "runSince", "observedAt"].filter((key) => key in b).map((key) => [key, /At$|Since$/.test(key) ? (b[key] ? "<time>" : b[key]) : b[key]])) : null; };
      const view = health.deliveryHealthView(status, { canFix: true, timeZone: null }) as { feeds?: Json[]; readAt?: unknown; source?: unknown } | null;
      return {
        statusKeys: status ? Object.keys(status).sort() : null, hasCheckedAt: Boolean(status?.checkedAt),
        timestamps: status ? Object.fromEntries(["lastLogCheckAt", "lastLogLineAt", "lastKillAt", "lastKillPostedAt"].map((key) => [key, key in status ? (status[key] ? "<time>" : status[key]) : "<absent>"])) : null,
        sourceKeys: status?.source ? Object.keys(status.source as Json).sort() : null,
        killfeed: pick(status?.killfeed), deathfeed: pick(status?.deathfeed),
        view: view ? { feeds: (view.feeds ?? []).map((feed) => Object.fromEntries(Object.entries(feed).filter(([, value]) => value !== undefined && value !== null && typeof value !== "function").map(([key, value]) => [key, typeof value === "string" ? value.replace(/\d+ (second|minute|hour)s? ago/g, "<age> ago").replace(/\b\d{1,2}:\d{2}\b/g, "<clock>") : value]))), hasReadAt: Boolean(view.readAt), hasSource: Boolean(view.source) } : null,
      };
    }
    case "adminHealth": {
      const admin = await site<{ adminBackend: Record<string, AnyFn> }>("lib/admin/backend");
      const full = typeof admin.adminBackend.healthFull === "function" ? await admin.adminBackend.healthFull() as { backendStatus?: unknown; backend?: Json } : null;
      const short = await admin.adminBackend.health() as Json;
      return { healthFull: full ? { backendStatus: full.backendStatus ?? null, backendKeys: Object.keys(full.backend ?? {}).sort(), overall: full.backend?.overall ?? null, components: Array.isArray(full.backend?.components) ? (full.backend!.components as Json[]).length : null, episodesKept: Boolean(full.backend && "episodes" in full.backend) } : null, healthKeys: Object.keys(short ?? {}).sort() };
    }
    case "runtime": {
      process.env.ADMIN_DISCORD_GUILD_ID = String(command.guild);
      const runtime = await site<{ getRuntimeStatus: AnyFn }>("lib/runtime/client");
      const status = await runtime.getRuntimeStatus(Number(command.server)) as Json;
      return { keys: Object.keys(status).sort(), available: status.available ?? null, workerRunning: status.workerRunning ?? null, hasHealth: "health" in status, hasEpisodes: "episodes" in status };
    }
    default: throw new Error(`unknown op ${String(command.op)}`);
  }
}

const lines = createInterface({ input: process.stdin });
let queue = Promise.resolve();
lines.on("line", (line) => {
  queue = queue.then(async () => {
    if (!line.trim()) return;
    const command = JSON.parse(line) as Json;
    who = { actor: (command.actor as string | null) ?? null, platformOwner: command.platformOwner === true };
    jar = { ...((command.cookies as Record<string, string> | undefined) ?? {}) };
    sent = [];
    let result: Json;
    try { result = { ok: true, ...(await run(command)) }; } catch (error) { result = { ok: false, ...fail(error) }; }
    process.stdout.write(`P21_OUT ${JSON.stringify({ id: command.id, ...result, sent })}\n`);
  });
});
lines.on("close", () => { void queue.then(() => process.exit(0)); });
