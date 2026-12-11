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
  or ((.Package | endswith("/internal/persistence/postgres") | not)
    and ((.Test // "") | test("(^TestPostgres|/postgres(/|$))") | not)))
