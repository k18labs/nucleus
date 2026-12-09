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

// PagePosition is an internal keyset position for the transport to encode in a cursor.
type PagePosition struct {
	CreatedAt time.Time
	ID        string
}

// Page contains a bounded project list and its continuation, if more projects exist.
type Page struct {
	Items []Project
	Next  *PagePosition
}
