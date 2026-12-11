import { Query } from "@effect/ui"
import { Effect } from "effect"
import { ApiError, PlaneTag, PlaneUpdateStatus } from "../domain/Fleet.ts"
import { FleetApi } from "../services/FleetApi.ts"

// Whether a newer plane release is out. The plane asks GitHub at most every
// few hours; the Plane page's "Check now" makes it ask again.
export class GetPlaneUpdate extends Query.Service<GetPlaneUpdate>()("fleet/GetPlaneUpdate", {
  success: PlaneUpdateStatus,
  error: ApiError,
  staleTime: "10 minutes",
  tags: [PlaneTag]
}) {
  static readonly layer = this.toLayer(Effect.gen(function*() {
    const api = yield* FleetApi
    return () => api.planeUpdate(false)
  }))
}
