import { Command, Component, Head, UiSchema } from "@effect/ui"
import { Html } from "@effect/ui/html"
import { Tabs } from "@effect/ui-kit"
import { Effect, Layer, Schema } from "effect"
import { AsyncResult } from "effect/reactivity"
import { CopyField } from "../../components/CopyField.ts"
import { ago, failureMessage, formatTime } from "../../components/view.ts"
import { McpTokenCreated, McpTokensTag } from "../../domain/Fleet.ts"
import { GetPlane } from "../../queries/GetPlane.ts"
import { ListMcpTokens } from "../../queries/ListMcpTokens.ts"
import { FleetApi } from "../../services/FleetApi.ts"

const Agent = Schema.Literals(["claude", "codex", "cursor"])
type Agent = typeof Agent.Type

export const ConnectPageMessage = UiSchema.TaggedEnum({
  SelectedLocalAgentTab: { value: Schema.String },
  SelectedRemoteAgentTab: { value: Schema.String },
  UpdatedTokenName: { name: Schema.String },
  SubmittedTokenForm: {},
  SucceededCreateMcpToken: { token: McpTokenCreated },
  FailedCreateMcpToken: { reason: Schema.String },
  ClickedRevokeToken: { id: Schema.String },
  SucceededRevokeMcpToken: {},
  FailedRevokeMcpToken: { reason: Schema.String }
})

export class CreateMcpToken extends Command.Service<CreateMcpToken>()("connect/CreateMcpToken", {
  args: { name: Schema.String },
  success: ConnectPageMessage,
  invalidates: () => [McpTokensTag]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return ({ name }) =>
      api.createMcpToken(name).pipe(Effect.match({
        onSuccess: (token) => ConnectPageMessage.SucceededCreateMcpToken({ token }),
        onFailure: (e) => ConnectPageMessage.FailedCreateMcpToken({ reason: e.message })
      }))
  }))
}

export class RevokeMcpToken extends Command.Service<RevokeMcpToken>()("connect/RevokeMcpToken", {
  args: { id: Schema.String },
  success: ConnectPageMessage,
  invalidates: () => [McpTokensTag]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return ({ id }) =>
      api.revokeMcpToken(id).pipe(Effect.match({
        onSuccess: () => ConnectPageMessage.SucceededRevokeMcpToken(),
        onFailure: (e) => ConnectPageMessage.FailedRevokeMcpToken({ reason: e.message })
      }))
  }))
}

const agents: ReadonlyArray<{ value: Agent; label: string }> = [
  { value: "claude", label: "Claude Code" },
  { value: "codex", label: "Codex" },
  { value: "cursor", label: "Cursor" }
]

const localSnippet = (agent: Agent): { text: string; where: string } => {
  switch (agent) {
    case "claude":
      return { where: "In a terminal:", text: "claude mcp add fleet -- fleet-plane mcp" }
    case "codex":
      return { where: "In a terminal:", text: "codex mcp add fleet -- fleet-plane mcp" }
    case "cursor":
      return {
        where: "In ~/.cursor/mcp.json:",
        text: JSON.stringify({ mcpServers: { fleet: { command: "fleet-plane", args: ["mcp"] } } }, null, 2)
      }
  }
}

const remoteSnippets = (agent: Agent, url: string, token: string): ReadonlyArray<{ text: string; where: string }> => {
  switch (agent) {
    case "claude":
      return [{
        where: "In a terminal on the agent's machine:",
        text: `claude mcp add --transport http fleet ${url} --header "Authorization: Bearer ${token}"`
      }]
    case "codex":
      return [
        {
          where: "In ~/.codex/config.toml:",
          text: `[mcp_servers.fleet]\nurl = "${url}"\nbearer_token_env_var = "FLEET_MCP_TOKEN"`
        },
        { where: "And in the environment Codex starts from:", text: `export FLEET_MCP_TOKEN=${token}` }
      ]
    case "cursor":
      return [{
        where: "In ~/.cursor/mcp.json:",
        text: JSON.stringify(
          { mcpServers: { fleet: { url, headers: { Authorization: `Bearer ${token}` } } } },
          null,
          2
        )
      }]
  }
}

const asAgent = (value: string): Agent => value === "codex" || value === "cursor" ? value : "claude"

const ConnectPageModel = Schema.Struct({
  localAgent: Agent,
  remoteAgent: Agent,
  tokenName: Schema.String,
  created: Schema.NullOr(McpTokenCreated),
  error: Schema.NullOr(Schema.String)
})
type ConnectPageModel = typeof ConnectPageModel.Type

const ConnectPageDef = Html.component({
  name: "ConnectPage",
  model: ConnectPageModel,
  message: ConnectPageMessage,
  queries: {
    plane: { query: GetPlane, args: () => ({}) },
    tokens: { query: ListMcpTokens, args: () => ({}) }
  },
  // A new token is shown once; don't keep it in browser history.
  restore: (model) => ({ ...model, created: null })
})

// The agent tabs: for this machine's agents, or with a new token and the
// endpoint, for a remote one.
const agentTabs = ConnectPageDef.fragment((h, model: ConnectPageModel, remote: { url: string; token: string } | null) =>
  Tabs(h, {
    key: remote === null ? "local" : "remote",
    props: {
      value: remote === null ? model.localAgent : model.remoteAgent,
      tabs: agents.map(({ value }) => ({ value }))
    },
    onEmit: {
      Selected: ({ value }) =>
        remote === null
          ? ConnectPageMessage.SelectedLocalAgentTab({ value })
          : ConnectPageMessage.SelectedRemoteAgentTab({ value })
    },
    view: (tabs) =>
      tabs.root(h.div.class("tabs")).children(
        tabs.list(h.div.class("tab-list")).children(
          agents.map(({ label, value }) => tabs.tab({ element: h.button.key(value).class("tab"), value }).children(label))
        ),
        agents.map(({ value: agent }) => {
          const snippets = remote === null ? [localSnippet(agent)] : remoteSnippets(agent, remote.url, remote.token)
          return tabs.panel({ element: h.div.key(agent).class("tab-panel"), value: agent })?.children(
            snippets.map((s, i) =>
              h.div.key(String(i)).children(
                h.p.class("muted").children(s.where),
                CopyField(h, {
                  key: `${remote === null ? "local" : "remote"}-${agent}-${i}`,
                  props: { text: s.text, label: s.where }
                })
              )
            )
          )
        })
      )
  }))

export const ConnectPageNoDeps = ConnectPageDef.make({
  init: () => ({ localAgent: "claude" as const, remoteAgent: "claude" as const, tokenName: "", created: null, error: null }),
  update: {
    SelectedLocalAgentTab: ($, { value }) => $.evolve({ localAgent: asAgent(value) }),
    SelectedRemoteAgentTab: ($, { value }) => $.evolve({ remoteAgent: asAgent(value) }),
    UpdatedTokenName: ($, { name }) => $.evolve({ tokenName: name }),
    SubmittedTokenForm: ($) =>
      $.model.tokenName.trim() === ""
        ? $.model
        : $.evolve({ error: null }).run(CreateMcpToken.make({ name: $.model.tokenName.trim() })),
    SucceededCreateMcpToken: ($, { token }) => $.evolve({ created: token, tokenName: "" }),
    FailedCreateMcpToken: ($, { reason }) => $.evolve({ error: reason }),
    ClickedRevokeToken: ($, { id }) =>
      $.evolve({ created: (c) => c !== null && c.id === id ? null : c }).run(RevokeMcpToken.make({ id })),
    SucceededRevokeMcpToken: ($) => $.model,
    FailedRevokeMcpToken: ($, { reason }) => $.evolve({ error: reason })
  },
  head: () => [Head.title("Connect an agent")],
  view: (h, model) => {
    const plane = AsyncResult.isSuccess(h.queries.plane) ? h.queries.plane.value : undefined
    const mcpUrl = plane?.mcp_url ?? model.created?.url
    return h.div.class("page").children(
      h.header.class("page-head").children(h.h1("Connect an agent")),
      h.section.class("card").children(
        h.h2("An agent on this machine"),
        h.p.class("muted").children(
          "Agents start ",
          h.code("fleet-plane mcp"),
          " themselves and talk to this plane over its local socket. No token is needed."
        ),
        agentTabs(h, model, null),
        h.p.class("muted", "small").children(
          "If fleet-plane isn't on the agent's PATH, use its full path. Then ask the agent to call fleet_machines."
        )
      ),
      h.section.class("card").children(
        h.h2("An agent on another machine"),
        h.p.class("muted").children(
          "A remote agent on your tailnet reaches the plane's MCP endpoint over HTTP with a token.",
          mcpUrl !== undefined ? " Endpoint: " : "",
          mcpUrl !== undefined ? h.code(mcpUrl) : ""
        ),
        h.form.class("inline").on("submit", ConnectPageMessage.SubmittedTokenForm()).children(
          h.input.attrs({ "aria-label": "Token name", placeholder: "Name, e.g. laptop" }).value(model.tokenName)
            .on("input", ({ value }) => ConnectPageMessage.UpdatedTokenName({ name: value })),
          h.button.attr("type", "submit").class("button", "primary")
            .disabled(model.tokenName.trim() === "" || h.isRunning(CreateMcpToken)).children("Create token")
        ),
        model.error !== null && h.p.class("error").attr("role", "alert").children(model.error),
        model.created !== null && h.div.class("created").children(
          h.p.class("banner", "good").children(
            h.strong(`Token "${model.created.name}" created.`),
            " It is shown only once: copy it into the agent's config now."
          ),
          mcpUrl === undefined
            ? CopyField(h, { key: "token", props: { text: model.created.token, label: "MCP token" } })
            : agentTabs(h, model, { url: mcpUrl, token: model.created.token })
        ),
        AsyncResult.match(h.queries.tokens, {
          onInitial: () => null,
          onFailure: ({ cause }) => h.p.class("error").children(failureMessage(cause)),
          onSuccess: ({ value: tokens }) =>
            tokens.length > 0 && h.table.class("table").children(
              h.thead(h.tr(h.th("Token"), h.th("Created"), h.th("Last used"), h.th(""))),
              h.tbody(tokens.map((t) =>
                h.tr.key(t.id).children(
                  h.td(h.strong(t.name), " ", h.span.class("muted", "small").children(t.id)),
                  h.td.class("small").children(formatTime(t.created)),
                  h.td.class("small").children(t.last_used !== undefined ? `${ago(t.last_used)} ago` : "never"),
                  h.td.class("right").children(
                    h.button.attr("type", "button").class("button", "small", "danger")
                      .on("click", ConnectPageMessage.ClickedRevokeToken({ id: t.id })).children("Revoke")
                  )
                )
              ))
            )
        })
      )
    )
  }
})

export const ConnectPage = ConnectPageNoDeps.pipe(
  Component.provide(
    Layer.mergeAll(GetPlane.layer, ListMcpTokens.layer, CreateMcpToken.layer, RevokeMcpToken.layer)
      .pipe(Layer.provide(FleetApi.layerHttp))
  )
)
