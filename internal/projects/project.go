// Package projects manages installation-level project metadata.
package projects

import "time"

type Status string

const StatusActive Status = "active"

type Project struct {
	ID        string
	Name      string
	Slug      string
	Status    Status
	CreatedAt time.Time
}
