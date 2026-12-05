/**
 * BargainProxy gateway — OpenCode v2 model discovery plugin.
 *
 * OpenCode only auto-polls a small hardcoded set of providers (Ollama, LM Studio,
 * vLLM). A custom OpenAI-compatible endpoint is a static provider: every model has
 * to be listed by hand, and nothing follows the gateway when a model is added
 * upstream. This plugin closes that gap through OpenCode's own public plugin API:
 * on every start it reads GET /v1/models from the local gateway and registers
 * whatever it finds, so adding a channel or model upstream needs no client edit.
 *
 * Install: copy this file to ~/.config/opencode/plugins/ and restart OpenCode.
 *
 * Division of labour with the config file — this matters, they are not
 * interchangeable:
 *
 *   `opencode.jsonc` -> declares the provider row and, per model, the *reasoning*
 *     effort ladder. Config.Model.Capabilities.reasoning is what OpenCode builds
 *     model variants from (`#low`, `#high`, `#max`); that field exists only in the
 *     config schema and is absent from the runtime Model.Info the plugin can write,
 *     so the plugin physically cannot supply it.
 *
 *   this plugin -> discovers the model list and each model's limit / modalities /
 *     tool support from the gateway at startup.
 *
 * Verified against OpenCode 2.4.2: a plugin-registered provider without a config
 * row gets no reasoning variants, and a config-declared model list is not visible
 * to the plugin's transform (so the two do not fight — config supplies variants,
 * this supplies the live inventory).
 *
 * ADD-ONLY, NEVER REWRITE
 * -----------------------
 * Where a model's on/off state actually lives (MEASURED 2026-11-27, OpenCode
 * 2.4.2), because this is easy to get wrong:
 *
 *   - The DESKTOP app's model switch is the desktop app's own state, stored in
 *     `%APPDATA%\ai.opencode.desktop\drafts.sqlite`, table `state`, row
 *     `opencode.global.dat` -> key `model` -> `user[]`, records shaped
 *     `{providerID, modelID, visibility: "hide" | "show"}`. The word `visibility`
 *     does not exist anywhere in the server packages, so this filter runs in the
 *     UI only — a plugin can neither read it nor disturb it. Models switched off
 *     in the desktop list therefore survive every restart and every plugin run.
 *
 *   - `disabled: true` in `opencode.jsonc` is a separate, server-side switch. It
 *     is applied AFTER the plugin transform (a plugin writing a model the config
 *     marked disabled cannot revive it).
 *
 * So neither kind of switch can be broken by discovery. What a full
 * `editor.models.set(PROVIDER_ID, discovered)` DID break is the model list the
 * user curated by hand: any entry written straight into the config (a private
 * model, a self-hosted endpoint, a per-model limit) was thrown away on every
 * start and replaced by the gateway's view. That is the reason for the
 * append-only rule below — not the hide switches.
 *
 * Rule: touch nothing that already exists; append only ids that are missing.
 *
 * One thing this deliberately cannot do is remove a model the gateway stopped
 * serving — there is no API to delete one, and doing it behind the user's back
 * would be worse. A stale entry is harmless: a request for it fails at the
 * gateway with a clear "no route" error rather than the model vanishing from a
 * list the user curated.
 */

import { Plugin, Provider, Model } from "@opencode/plugin";
import { readFileSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";

const BASE = process.env.BARGAINPROXY_BASE_URL ?? "http://127.0.0.1:13140/v1";
const PROVIDER_ID = "bargainproxy";
const PACKAGE = "@opencode/ai/providers/openai-compatible";

/**
 * The string OpenCode insists on having in the credential slot. The local gateway
 * ships with an empty `api_key` and does not check this value — OpenCode simply
 * refuses to send a request when the field is empty ("Missing auth credential:
 * apiKey"). It becomes a real secret only once the gateway sets an api_key of its
 * own, at which point this must be replaced with that value.
 */
const PLACEHOLDER_KEY = "opencode";

/** Model ids the config declares for this provider (the only place reasoning can live). */
interface DeclaredModels {
  hasProvider: boolean;
  ids: Set<string>;
}

/**
 * Read OpenCode's config and collect the model ids it declares for this
 * provider. The runtime Model.Info the plugin can write has NO `reasoning`
 * field, so replacing a config model with it drops the effort ladder. OpenCode
 * normally merges the config on top, but a hot reload can run this plugin after
 * that merge; skipping configured ids makes the result order-independent.
 */
function declaredModels(): DeclaredModels {
  const home = homedir();
  const candidates: string[] = [];
  if (process.env.OPENCODE_CONFIG) candidates.push(process.env.OPENCODE_CONFIG);
  candidates.push(
    join(home, ".config", "opencode", "opencode.jsonc"),
    join(home, ".config", "opencode", "opencode.json"),
    join(home, ".config", "opencode", "config.json"),
  );
  for (const path of candidates) {
    try {
      const doc = JSON.parse(stripJsonc(readFileSync(path, "utf8"))) as {
        providers?: Record<string, { models?: Record<string, unknown> }>;
      };
      const provider = doc?.providers?.[PROVIDER_ID];
      if (!provider) continue;
      return { hasProvider: true, ids: new Set(Object.keys(provider.models ?? {})) };
    } catch {
      // missing / unparsable: try the next candidate
    }
  }
  return { hasProvider: false, ids: new Set() };
}

/** Strip // and block comments outside strings so JSON.parse accepts JSONC. */
function stripJsonc(text: string): string {
  let out = "";
  let inString = false;
  let escape = false;
  for (let i = 0; i < text.length; i++) {
    const c = text[i];
    if (inString) {
      out += c;
      if (escape) escape = false;
      else if (c === "\\") escape = true;
      else if (c === '"') inString = false;
      continue;
    }
    if (c === '"') {
      inString = true;
      out += c;
      continue;
    }
    if (c === "/" && text[i + 1] === "/") {
      while (i < text.length && text[i] !== "\n") i++;
      out += "\n";
      continue;
    }
    if (c === "/" && text[i + 1] === "*") {
      i += 2;
      while (i < text.length && !(text[i] === "*" && text[i + 1] === "/")) i++;
      i += 1;
      continue;
    }
    out += c;
  }
  return out;
}

/** Wire shape of one entry in GET /v1/models (gateway dialect + models.dev keys). */
interface UpstreamModel {
  id: string;
  limit?: { context?: number; output?: number };
  context_length?: number;
  max_output_tokens?: number;
  modalities?: { input?: string[]; output?: string[] };
  tool_call?: boolean;
  // The gateway declares this per model. OpenCode 2.4.2's runtime
  // Model.Info.capabilities has no structured-output slot (only tools /
  // freeform / input / output / temperature), so this plugin cannot carry it;
  // the field is kept here so the wire shape stays documented.
  structured_output?: boolean;
}

function toModelInfo(raw: UpstreamModel): Model.Info {
  const providerID = Provider.ID.make(PROVIDER_ID);
  const base = Model.Info.default(providerID, Model.ID.make(raw.id));

  // The gateway omits capability keys for models that have no spec row rather
  // than padding them (see internal/server/models_shape.go). When a key is
  // absent we keep Model.Info.default's value instead of inventing a number:
  // default is context 200_000 / output 32_000, tools on, text+image in.
  return {
    ...base,
    name: raw.id,
    limit: {
      context: raw.limit?.context ?? raw.context_length ?? base.limit.context,
      output: raw.limit?.output ?? raw.max_output_tokens ?? base.limit.output,
    },
    capabilities: {
      ...base.capabilities,
      tools: raw.tool_call ?? base.capabilities.tools,
      input: raw.modalities?.input ?? base.capabilities.input,
      output: raw.modalities?.output ?? base.capabilities.output,
    },
  } as Model.Info;
}

export default Plugin.define({
  id: "bargainproxy-discover",
  async setup(ctx) {
    const controller = new AbortController();
    const timeout = setTimeout(() => controller.abort(), 5000);

    let models: Model.Info[] = [];
    try {
      const res = await fetch(`${BASE}/models`, {
        signal: controller.signal,
        headers: { Authorization: `Bearer ${PLACEHOLDER_KEY}` },
      });
      if (res.ok) {
        const payload = (await res.json()) as { data?: UpstreamModel[] };
        models = (payload.data ?? []).filter((m) => m?.id).map(toModelInfo);
      }
    } catch {
      // Gateway down or slow: leave the provider untouched rather than replacing
      // a working model list with an empty one. A restart retries.
    } finally {
      clearTimeout(timeout);
    }

    if (models.length === 0) return;

    const declared = declaredModels();

    await ctx.provider.transform((editor) => {
      const providerID = Provider.ID.make(PROVIDER_ID);
      const existing = editor.get(PROVIDER_ID);
      if (!existing) {
        // The config owns the provider row. The runtime Model.Info cannot carry
        // a reasoning ladder, so adding the provider here would shadow the
        // config models during a hot reload and drop the ladder. Leave it to
        // the config; only a config-less install gets the discovered list.
        if (declared.hasProvider) return;
        editor.add({
          info: {
            ...Provider.Info.empty(providerID),
            name: "BargainProxy",
            package: PACKAGE,
            settings: { baseURL: BASE, apiKey: PLACEHOLDER_KEY },
          },
          models,
        });
        return;
      }

      // Append ONLY ids that are neither in the editor nor in the config. The
      // config-declared models keep their reasoning ladder; replacing them with
      // the plugin's Model.Info (no reasoning field) is the reload race that
      // made the effort ladder flicker.
      const have = new Set(existing.models.keys());
      const missing = models.filter((m) => !have.has(m.id) && !declared.ids.has(m.id));
      if (missing.length === 0) return;

      editor.models.set(PROVIDER_ID, [...existing.models.values(), ...missing]);
    });
  },
});
