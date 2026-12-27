# TLA+ Specs

Modules:
- `DualActor.tla`
- `OperationStream.tla`
- `DiskPipeline.tla`
- `FinalizerRecovery.tla`
- `SchedulerLifecycle.tla` (`SchedulerLifecycle_Recheck.cfg`, `SchedulerLifecycle_RecheckBT.cfg`, `SchedulerLifecycle_RecheckHTTP.cfg` verify manual recheck safety, `MaxGen = 3` liveness, and no-escape deadlock freedom under `AllowRecheck = TRUE`)
- `RangeSteal.tla`
- `BTSessionHandshake.tla`
