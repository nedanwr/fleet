import { Command, Component, Head, UiSchema } from "@effect/ui"
import { Html } from "@effect/ui/html"
import { RadioGroup, Tabs } from "@effect/ui-kit"
import { Effect, Layer, Schema } from "effect"
import { AsyncResult } from "effect/reactivity"
import { CopyField } from "../../components/CopyField.ts"
import { Badge, failureMessage, formatTime } from "../../components/view.ts"
import { type Device, InstallJob, JoinToken, NodesTag } from "../../domain/Fleet.ts"
import { GetInstall, ListDevices } from "../../queries.ts"
import { machineUrl } from "../../routes.ts"
import { FleetApi } from "../../services/FleetApi.ts"

const RunAsKind = Schema.Literals(["fleet", "user", "root"])
type RunAsKind = typeof RunAsKind.Type
const Platform = Schema.Literals(["unix", "windows"])

export const AddMachinePageMessage = UiSchema.TaggedEnum({
  SelectedMethod: { ssh: Schema.Boolean },
  ClickedGenerate: {},
  SucceededIssueToken: { token: JoinToken },
  FailedIssueToken: { reason: Schema.String },
  SelectedPlatformTab: { value: Schema.String },
  UpdatedTarget: { target: Schema.String },
  ClickedDevice: { name: Schema.String },
  PickedRunAs: { value: Schema.String },
  UpdatedRunAsUser: { user: Schema.String },
  ToggledRootConfirmed: { checked: Schema.Boolean },
  SubmittedPushForm: {},
  SucceededStartInstall: { job: InstallJob },
  FailedStartInstall: { reason: Schema.String },
  ClickedInstallAnother: {}
})

export class IssueToken extends Command.Service<IssueToken>()("add/IssueToken", {
  success: AddMachinePageMessage
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return () =>
      api.issueToken.pipe(Effect.match({
        onSuccess: (token) => AddMachinePageMessage.SucceededIssueToken({ token }),
        onFailure: (e) => AddMachinePageMessage.FailedIssueToken({ reason: e.message })
      }))
  }))
}

export class StartInstall extends Command.Service<StartInstall>()("add/StartInstall", {
  args: { target: Schema.String, run_as: Schema.String, allow_root: Schema.Boolean },
  success: AddMachinePageMessage,
  invalidates: () => [NodesTag]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return (req) =>
      api.startInstall(req).pipe(Effect.match({
        onSuccess: (job) => AddMachinePageMessage.SucceededStartInstall({ job }),
        onFailure: (e) => AddMachinePageMessage.FailedStartInstall({ reason: e.message })
      }))
  }))
}

const runAsItems: ReadonlyArray<{ value: RunAsKind; label: string; help: string }> = [
  { value: "fleet", label: "A new fleet user", help: "Recommended. The installer creates it." },
  { value: "user", label: "An existing user", help: "Agent commands get that user's access." },
  { value: "root", label: "Root / SYSTEM", help: "No privilege separation. Strongly discouraged." }
]

const AddMachinePageModel = Schema.Struct({
    ssh: Schema.Boolean,
    token: Schema.NullOr(JoinToken),
    tokenError: Schema.NullOr(Schema.String),
    platform: Platform,
    target: Schema.String,
    runAs: RunAsKind,
    runAsUser: Schema.String,
    rootConfirmed: Schema.Boolean,
    installId: Schema.NullOr(Schema.String),
    installError: Schema.NullOr(Schema.String)
})
type AddMachinePageModel = typeof AddMachinePageModel.Type

const AddMachinePageDef = Html.component({
  name: "AddMachinePage",
  model: AddMachinePageModel,
  message: AddMachinePageMessage,
  queries: {
    devices: { query: ListDevices, args: () => ({}) },
    install: { query: GetInstall, args: ({ model }) => model.installId === null ? undefined : { id: model.installId } }
  }
})

const installCommand = AddMachinePageDef.fragment((h, model: AddMachinePageModel) => {
  const install = model.token?.install
  return h.section.children(
    h.p.class("muted").children(
      "Run the command on the new machine to download fleet-node over your tailnet. The installer asks which account will run agent commands, pairs the machine and starts the service."
    ),
    model.token === null
      ? h.div.class("actions").children(
        h.button.attr("type", "button").class("button", "primary").disabled(h.isRunning(IssueToken))
          .on("click", AddMachinePageMessage.ClickedGenerate())
          .children(h.isRunning(IssueToken) ? "Generating…" : "Generate install command")
      )
      : install === undefined
      ? h.p.class("error").children("The plane has no tailnet address yet, so it can't build an install command.")
      : Tabs(h, {
        props: { value: model.platform, tabs: [{ value: "unix" }, { value: "windows" }] },
        onEmit: { Selected: ({ value }) => AddMachinePageMessage.SelectedPlatformTab({ value }) },
        view: (tabs) =>
          tabs.root(h.div.class("tabs")).children(
            tabs.list(h.div.class("segments")).children(
              tabs.tab({ element: h.button.class("tab"), value: "unix" }).children("Linux & macOS"),
              tabs.tab({ element: h.button.class("tab"), value: "windows" }).children("Windows")
            ),
            tabs.panel({ element: h.div.class("tab-panel"), value: "unix" })?.children(
              h.p.class("muted").children("In a terminal on the machine (it asks for sudo if you aren't root):"),
              CopyField(h, { key: "sh", props: { text: install.sh, label: "Install command for Linux and macOS" } })
            ),
            tabs.panel({ element: h.div.class("tab-panel"), value: "windows" })?.children(
              h.p.class("muted").children("In PowerShell, run as administrator:"),
              CopyField(h, {
                key: "ps",
                props: { text: install.powershell, label: "Install command for Windows" }
              })
            )
          )
      }),
    model.token !== null && h.p.class("muted", "small").children(
      `The token in it works once and expires at ${formatTime(model.token.expires_at)}. `,
      h.button.attr("type", "button").class("link").on("click", AddMachinePageMessage.ClickedGenerate())
        .children("New command")
    ),
    model.tokenError !== null && h.p.class("error").attr("role", "alert").children(model.tokenError),
    h.details.class("hint").children(
      h.summary("The machine isn't on my tailnet yet"),
      h.p("Install Tailscale and sign in before running the Fleet command. On Linux, run:"),
      CopyField(h, {
        key: "ts-unix",
        props: { text: "curl -fsSL https://tailscale.com/install.sh | sh && sudo tailscale up", label: "Install Tailscale on Linux" }
      }),
      h.p.class("muted").children(
        "On Windows and macOS, get Tailscale from tailscale.com/download."
      ),
      h.p.class("muted").children(
        "Over SSH, Fleet can install Tailscale on Linux and on Windows with winget. Follow any sign-in link in the install log."
      )
    )
  )
})

const DeviceList = AddMachinePageDef.fragment((h, devices: ReadonlyArray<Device>, target: string) => {
  const free = devices.filter((d) => d.node_id === undefined)
  return free.length === 0
    ? h.p.class("muted", "small").children("No other tailnet devices or ~/.ssh/config hosts found. Type an SSH destination.")
    : h.ul.class("devices").attr("aria-label", "Machines you can install on").children(free.map((d) =>
      h.li.key(d.name).children(
        h.button.attr("type", "button").class("device", d.name === target && "selected")
          .attr("aria-pressed", d.name === target ? "true" : "false")
          .on("click", AddMachinePageMessage.ClickedDevice({ name: d.name })).children(
            d.source === "tailnet"
              ? h.span.class("dot", d.online ? "online" : "offline").attr("aria-label", d.online ? "online" : "offline")
              : h.span.class("dot", "unknown").attr("aria-hidden", "true"),
            h.span.class("device-name").children(d.name),
            d.os !== undefined && d.os !== "" && h.span.class("muted", "small").children(d.os),
            Badge(h, "neutral").children(d.source === "tailnet" ? "tailnet" : "ssh config")
          )
      )
    ))
})

const pushProgress = AddMachinePageDef.fragment((h) =>
  AsyncResult.match(h.queries.install, {
    onInitial: () => h.p.class("muted").children("Starting…"),
    onFailure: ({ cause }) => h.p.class("error").children(failureMessage(cause)),
    onSuccess: ({ value: job }) =>
      h.div.class("progress").children(
        h.p.class("progress-step").children(
          job.state === "running" && h.span.class("spinner").attr("aria-hidden", "true"),
          job.state === "done"
            ? Badge(h, "good").children("Done")
            : job.state === "failed"
            ? Badge(h, "danger").children("Failed")
            : null,
          h.span.attr("role", "status").children(`${job.target}: ${job.step}`)
        ),
        job.error !== undefined && h.p.class("error").attr("role", "alert").children(job.error),
        h.pre.class("log").attr("aria-label", "Install log").children(job.log),
        h.div.class("actions").children(
          job.node_id !== undefined && job.state === "done" &&
            h.a.attr("href", machineUrl(job.node_id)).class("button", "primary").children("Open machine"),
          job.state !== "running" &&
            h.button.attr("type", "button").class("button").on("click", AddMachinePageMessage.ClickedInstallAnother())
              .children(job.state === "failed" ? "Try again" : "Install another")
        )
      )
  }))

const pushInstall = AddMachinePageDef.fragment((h, model: AddMachinePageModel) => {
  const ready = model.target.trim() !== "" &&
    (model.runAs !== "user" || model.runAsUser.trim() !== "") &&
    (model.runAs !== "root" || model.rootConfirmed)
  return h.section.children(
    h.p.class("muted").children(
      "Fleet uses the plane machine’s SSH config and agent. Connect as root, a user with passwordless sudo, or a Windows administrator."
    ),
    model.installId !== null
      ? pushProgress(h)
      : h.form.on("submit", AddMachinePageMessage.SubmittedPushForm()).children(
        AsyncResult.match(h.queries.devices, {
          onInitial: () => h.p.class("muted", "small").children("Looking for machines…"),
          onFailure: () => null,
          onSuccess: ({ value }) => DeviceList(h, value, model.target)
        }),
        h.label.class("field").children(
          h.span("SSH destination"),
          h.input.attrs({ placeholder: "user@host", autocomplete: "off", spellcheck: "false" })
            .value(model.target)
            .on("input", ({ value }) => AddMachinePageMessage.UpdatedTarget({ target: value }))
        ),
        h.fieldset.class("field").children(
          h.legend("Agent commands run as"),
          RadioGroup(h, {
            props: { value: model.runAs, items: runAsItems.map(({ value }) => ({ value })), name: "run_as" },
            onEmit: { Picked: ({ value }) => AddMachinePageMessage.PickedRunAs({ value }) },
            view: (radioGroup) =>
              radioGroup.root(h.div.class("choices").attr("aria-label", "Run agent commands as")).children(
                runAsItems.map(({ help, label, value }) =>
                  h.label.key(value).class("choice", value === "root" && "danger").children(
                    radioGroup.radio({ element: h.button.class("radio"), value }).children(
                      radioGroup.indicator({ element: h.span.class("radio-dot"), value })
                    ),
                    h.span(h.strong(label), h.span.class("muted").children(help))
                  )
                )
              )
          }),
          model.runAs === "user" && h.input.attrs({ "aria-label": "User name", placeholder: "user name" })
            .value(model.runAsUser)
            .on("input", ({ value }) => AddMachinePageMessage.UpdatedRunAsUser({ user: value })),
          model.runAs === "root" && h.label.class("confirm").children(
            h.input.attr("type", "checkbox").checked(model.rootConfirmed).disabled(h.isRunning(StartInstall))
              .on("change", ({ checked }) => AddMachinePageMessage.ToggledRootConfirmed({ checked })),
            "I understand agent commands will be able to do anything on this machine."
          )
        ),
        model.installError !== null && h.p.class("error").attr("role", "alert").children(model.installError),
        h.div.class("actions").children(
          h.button.attr("type", "submit").class("button", "primary").disabled(!ready || h.isRunning(StartInstall))
            .children("Install")
        )
      )
  )
})

export const AddMachinePageNoDeps = AddMachinePageDef.make({
  init: () => ({
    ssh: false,
    token: null,
    tokenError: null,
    platform: "unix" as const,
    target: "",
    runAs: "fleet" as const,
    runAsUser: "",
    rootConfirmed: false,
    installId: null,
    installError: null
  }),
  update: {
    SelectedMethod: ($, { ssh }) => $.evolve({ ssh }),
    ClickedGenerate: ($) => $.evolve({ tokenError: null }).run(IssueToken.make()),
    SucceededIssueToken: ($, { token }) => $.evolve({ token }),
    FailedIssueToken: ($, { reason }) => $.evolve({ tokenError: reason }),
    SelectedPlatformTab: ($, { value }) => $.evolve({ platform: value === "windows" ? "windows" : "unix" }),
    UpdatedTarget: ($, { target }) => $.evolve({ target }),
    ClickedDevice: ($, { name }) => $.evolve({ target: name }),
    PickedRunAs: ($, { value }) => $.evolve({ runAs: value === "user" || value === "root" ? value : "fleet" }),
    UpdatedRunAsUser: ($, { user }) => $.evolve({ runAsUser: user }),
    ToggledRootConfirmed: ($, { checked }) => $.evolve({ rootConfirmed: checked }),
    SubmittedPushForm: ($) => {
      const m = $.model
      const runAs = m.runAs === "user" ? m.runAsUser.trim() : m.runAs === "root" ? "root" : "fleet"
      return $.evolve({ installError: null }).run(
        StartInstall.make({ target: m.target.trim(), run_as: runAs, allow_root: m.runAs === "root" })
      )
    },
    SucceededStartInstall: ($, { job }) => $.evolve({ installId: job.id }),
    FailedStartInstall: ($, { reason }) => $.evolve({ installError: reason }),
    ClickedInstallAnother: ($) => $.evolve({ installId: null, target: "", rootConfirmed: false })
  },
  head: () => [Head.title("Add machine")],
  view: (h, model) =>
    h.div.class("page", "setup").children(
      h.header.class("page-head").children(h.h1("Add machine")),
      h.div.class("tab-list").attr("role", "group").attr("aria-label", "Installation method").children(
        h.button.class("tab").attr("aria-pressed", model.ssh ? "false" : "true")
          .on("click", AddMachinePageMessage.SelectedMethod({ ssh: false })).children("Run a command yourself"),
        h.button.class("tab").attr("aria-pressed", model.ssh ? "true" : "false")
          .on("click", AddMachinePageMessage.SelectedMethod({ ssh: true })).children("Let Fleet use SSH")
      ),
      !model.ssh && (h.isRunning(StartInstall) || model.installId !== null) &&
        h.p.attr("role", "status").children(AsyncResult.match(h.queries.install, {
          onInitial: () => "Starting SSH install…",
          onFailure: () => "SSH install status unavailable.",
          onSuccess: ({ value }) => `SSH install on ${value.target}: ${value.state === "running" ? value.step : value.state}`
        })),
      model.ssh ? pushInstall(h, model) : installCommand(h, model)
    )
})

export const AddMachinePage = AddMachinePageNoDeps.pipe(
  Component.provide(
    Layer.mergeAll(ListDevices.layer, GetInstall.layer, IssueToken.layer, StartInstall.layer)
      .pipe(Layer.provide(FleetApi.layerHttp))
  )
)
