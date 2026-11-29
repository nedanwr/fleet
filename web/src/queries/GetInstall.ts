import { Query } from "@effect/ui"
import { AsyncResult } from "effect/reactivity"
import { Effect, Schema } from "effect"
import { ApiError, InstallJob } from "../domain/Fleet.ts"
import { FleetApi } from "../services/FleetApi.ts"

// A push install's progress, polled every second until it finishes.
export class GetInstall extends Query.Service<GetInstall>()("fleet/GetInstall", {
  args: { id: Schema.String },
  success: InstallJob,
  error: ApiError,
  staleTime: 0,
  refetchInterval: (result) =>
    AsyncResult.isSuccess(result) && result.value.state !== "running" ? undefined : "1 second"
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return ({ id }) => api.install(id)
  }))
}
