any(.[]; .Action == "pass" and .Test == "TestPersistenceContract/postgres"
  and (.Package | endswith("/internal/conformance")))
and any(.[]; .Action == "pass" and .Test == "TestConfiguredDatabaseMigrateAndDoctor/postgres"
  and (.Package | endswith("/cmd/nucleus")))
and any(.[]; .Action == "pass" and .Test == "TestCheckMigrationsUsesOnlyCurrentSchemaCatalog"
  and (.Package | endswith("/internal/persistence/postgres")))
and any(.[]; .Action == "pass" and .Test == "TestPostgresSkipsLockedJob"
  and (.Package | endswith("/internal/queues")))
and any(.[]; .Action == "pass" and .Test == "TestWorkerCrashReopen/sqlite"
  and (.Package | endswith("/internal/core")))
and any(.[]; .Action == "pass" and .Test == "TestWorkerCrashReopen/postgres"
  and (.Package | endswith("/internal/core")))
and any(.[]; .Action == "pass" and .Test == "TestPostgresLeaseSurvivesWorkerClockSkew"
  and (.Package | endswith("/internal/queues")))
and any(.[]; .Action == "pass" and .Test == "TestQueueEnqueueAndScope/postgres"
  and (.Package | endswith("/internal/queues")))
and any(.[]; .Action == "pass" and .Test == "TestQueueFencingRetriesAndDeadLetters/postgres"
  and (.Package | endswith("/internal/queues")))
and any(.[]; .Action == "pass" and .Test == "TestScheduleTickRestartAndConcurrentOccurrence/postgres"
  and (.Package | endswith("/internal/queues")))
and any(.[]; .Action == "pass" and .Test == "TestPostgresSchedulerJoiningAndSessionLoss"
  and (.Package | endswith("/internal/queues")))
and any(.[]; .Action == "pass" and .Test == "TestDurableQueuesMigration"
  and (.Package | endswith("/internal/persistence/postgres")))
and any(.[]; .Action == "pass" and .Test == "TestDurableQueuesMigration"
  and (.Package | endswith("/internal/persistence/sqlite")))
and all(.[]; .Action != "skip" or (.Test // "") == ""
  or (.Package | endswith("/tests/conformance") and .Test == "TestPostgresRecordLoadAtFixedRate")
  or (.Package | endswith("/functionworker") and .Test == "TestWorkerCgroupConfiguresAndRemovesLimit")
  or (.Package | endswith("/internal/functionworker") and ((.Test // "") | test("^(TestIsolatedWorkerBoundsInfiniteStartFunction|TestIsolatedWorkerMemoryLimitUnderDelegatedCgroup|TestIsolatedWorkerParentCancellation|TestIsolatedWorkerRoundTripAndTimeout|TestIsolatedWorkerWithDelegatedCgroup|TestLauncherCancellationDuringStartupAndFraming|TestLauncherDoesNotStartForPreCancelledContext|TestLauncherEnforcesPerProcessWorkerCapacity|TestLauncherKillsWorkerThatHangsAfterSuccessFrame|TestLauncherReleasesCapacityAfterCancelledWorkers|TestLauncherReturnsWhenWorkerCrashes|TestWorkerCgroupAllocationProbe|TestWorkerCgroupKernelPlacement|TestWorkerCgroupConfiguresAndRemovesLimit|TestWorkerDiesWhenParentProcessDies|TestWorkerParentDeathProbe)$")))
  or ((.Package | endswith("/tests/conformance")) and ((.Test // "") | test("^(TestFreshInstallGRPC|TestRecordLoadAtFixedRate|TestPostgresRecordLoadAtFixedRate|TestRealtimeDeliveryAtFixedRate)$")))
  or ((.Package | endswith("/internal/storage/s3")) and ((.Test // "") | test("^TestRustFS")))
  or ((.Package | endswith("/internal/core")) and ((.Test // "") | test("^TestS3")))
  or ((.Package | endswith("/internal/core")) and .Test == "TestConsoleChromium")
  or ((.Package | endswith("/internal/core")) and .Test == "TestTypeScriptSDKConsumers")
  or ((.Package | endswith("/internal/persistence/sqlite")) and .Test == "TestValidateLocalPathRejectsWindowsNetworkNamespaces")
  or ((.Package | endswith("/internal/persistence/postgres") | not)
    and ((.Test // "") | test("(^TestPostgres|/postgres(/|$))") | not)))
