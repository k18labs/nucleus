package queues

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

// Every is an elapsed interval in whole milliseconds. Creation and edits start
// a new phase with the first occurrence one interval after the mutation.
type ScheduleDefinition struct {
	QueueID, Handler string
	Payload          json.RawMessage
	Every            time.Duration
}
type Schedule struct {
	ScheduleDefinition
	ProjectID, ID string
	NextRun       time.Time
	Active        bool
}

type scheduleRepository interface {
	saveSchedule(context.Context, identity.ProjectScope, string, ScheduleDefinition, time.Time) (Schedule, error)
	getSchedule(context.Context, identity.ProjectScope, string, string) (Schedule, error)
	disableSchedule(context.Context, identity.ProjectScope, string, string) error
	runScheduler(context.Context, WorkerScope, time.Duration, time.Time, func(scheduleWriter, time.Time) error) error
}

func validInterval(d time.Duration) bool {
	return d >= time.Minute && d <= 365*24*time.Hour && d%time.Millisecond == 0
}

func (s *Service) CreateSchedule(ctx context.Context, scope identity.ProjectScope, def ScheduleDefinition) (Schedule, error) {
	return s.saveSchedule(ctx, scope, "", def)
}

func (s *Service) UpdateSchedule(ctx context.Context, scope identity.ProjectScope, id string, def ScheduleDefinition) (Schedule, error) {
	if err := queueServiceScope(scope); err != nil {
		return Schedule{}, err
	}
	if !validID(id) {
		return Schedule{}, ErrNotFound
	}
	return s.saveSchedule(ctx, scope, id, def)
}

func (s *Service) saveSchedule(ctx context.Context, scope identity.ProjectScope, id string, def ScheduleDefinition) (Schedule, error) {
	if err := queueServiceScope(scope); err != nil {
		return Schedule{}, err
	}
	if _, ok := s.registry.Resolve(def.Handler); !ok {
		return Schedule{}, ErrInvalid
	}
	if err := validateBoundedJSON(def.Payload, s.limits.MaxPayloadBytes); err != nil {
		return Schedule{}, err
	}
	return s.repo.saveSchedule(ctx, scope, id, def, s.clock())
}

func (s *Service) GetSchedule(ctx context.Context, scope identity.ProjectScope, queueID, id string) (Schedule, error) {
	return s.repo.getSchedule(ctx, scope, queueID, id)
}

func (s *Service) DisableSchedule(ctx context.Context, scope identity.ProjectScope, queueID, id string) error {
	return s.repo.disableSchedule(ctx, scope, queueID, id)
}

const scheduleColumns = "project_id,id,queue_id,handler,payload_json,interval_ms,next_run,active"

func scanSchedule(row scanner) (Schedule, error) {
	var s Schedule
	var ms int64
	var raw []byte
	ts := dbx.Timestamp{Layout: timeLayout}
	if err := row.Scan(&s.ProjectID, &s.ID, &s.QueueID, &s.Handler, &raw, &ms, &ts, &s.Active); err != nil {
		return Schedule{}, err
	}
	next, err := time.Parse(timeLayout, ts.String)
	if err != nil {
		return Schedule{}, err
	}
	s.Every = time.Duration(ms) * time.Millisecond
	s.NextRun = next
	s.Payload = raw
	return s, nil
}

func scheduleIDs(scope identity.ProjectScope, queueID, id string) error {
	if err := queueServiceScope(scope); err != nil {
		return err
	}
	if !validID(queueID) || !validID(id) {
		return ErrNotFound
	}
	return nil
}
func (r *repository) getSchedule(ctx context.Context, scope identity.ProjectScope, queueID, id string) (Schedule, error) {
	if err := scheduleIDs(scope, queueID, id); err != nil {
		return Schedule{}, err
	}
	s, err := scanSchedule(r.db.QueryRowContext(ctx, "SELECT "+scheduleColumns+" FROM schedules WHERE project_id=? AND queue_id=? AND id=?", scope.ProjectID(), queueID, id))
	return s, databaseError(ctx, err)
}

func (r *repository) saveSchedule(ctx context.Context, scope identity.ProjectScope, id string, def ScheduleDefinition, now time.Time) (Schedule, error) {
	if err := queueServiceScope(scope); err != nil {
		return Schedule{}, err
	}
	if !validID(def.QueueID) || (id != "" && !validID(id)) {
		return Schedule{}, ErrNotFound
	}
	if !textID(def.Handler, 128) || !validInterval(def.Every) || !validTime(now) || !validTime(now.Add(def.Every)) {
		return Schedule{}, ErrInvalid
	}
	raw, err := canonicalJSON(def.Payload)
	if err != nil {
		return Schedule{}, err
	}
	tx, err := r.beginWrite(ctx)
	if err != nil {
		return Schedule{}, err
	}
	defer tx.Rollback()
	next := stamp(now.Add(def.Every))
	var s Schedule
	action := "schedule.update"
	if id == "" {
		action = "schedule.create"
		generated, err := uuid.NewRandom()
		if err != nil {
			return Schedule{}, ErrPersistence
		}
		s, err = scanSchedule(tx.QueryRowContext(ctx, `INSERT INTO schedules(project_id,id,queue_id,handler,payload_json,interval_ms,next_run,active)
 SELECT project_id,?,id,?,?,?,?,TRUE FROM queues WHERE project_id=? AND id=? RETURNING `+scheduleColumns, generated.String(), def.Handler, string(raw), def.Every.Milliseconds(), next, scope.ProjectID(), def.QueueID))
		if err != nil {
			return Schedule{}, databaseError(ctx, err)
		}
	} else {
		s, err = scanSchedule(tx.QueryRowContext(ctx, `UPDATE schedules SET handler=?,payload_json=?,interval_ms=?,next_run=?
 WHERE project_id=? AND queue_id=? AND id=? RETURNING `+scheduleColumns, def.Handler, string(raw), def.Every.Milliseconds(), next, scope.ProjectID(), def.QueueID, id))
		if err != nil {
			return Schedule{}, databaseError(ctx, err)
		}
	}
	if err := scheduleAudit(ctx, tx, s.ProjectID, action, "schedule", s.ID); err != nil {
		return Schedule{}, err
	}
	if err := tx.Commit(); err != nil {
		return Schedule{}, databaseError(ctx, err)
	}
	return s, nil
}

func (r *repository) disableSchedule(ctx context.Context, scope identity.ProjectScope, queueID, id string) error {
	if err := scheduleIDs(scope, queueID, id); err != nil {
		return err
	}
	tx, err := r.beginWrite(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var active bool
	err = tx.QueryRowContext(ctx, "SELECT active FROM schedules WHERE project_id=? AND queue_id=? AND id=?"+jobLock(tx.Dialect()), scope.ProjectID(), queueID, id).Scan(&active)
	if err != nil {
		return databaseError(ctx, err)
	}
	if !active {
		return nil
	}
	if _, err := tx.ExecContext(ctx, "UPDATE schedules SET active=FALSE WHERE project_id=? AND queue_id=? AND id=?", scope.ProjectID(), queueID, id); err != nil {
		return databaseError(ctx, err)
	}
	if err := scheduleAudit(ctx, tx, scope.ProjectID(), "schedule.disable", "schedule", id); err != nil {
		return err
	}
	return databaseError(ctx, tx.Commit())
}

func scheduleAudit(ctx context.Context, tx *dbx.Tx, project, action, target, id string) error {
	meta, err := queueAuditMetadata(ctx, action)
	if err != nil {
		return err
	}
	meta.TargetType, meta.TargetID = target, id
	_, err = audit.NewRepository(nil).AppendProjectAttemptTx(ctx, tx, project, nil, meta)
	return databaseError(ctx, err)
}
