// Package projects manages installation-level project metadata.
package projects

import "time"

type Status string

const StatusActive Status = "active"

type Project struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Slug      string    `json:"slug"`
	Status    Status    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
}

// PagePosition is an internal keyset position for the transport to encode in a cursor.
type PagePosition struct {
	CreatedAtKey string // Exact SQLite sort key or UTC PostgreSQL timestamp.
	ID           string
}

// Page contains a bounded project list and its continuation, if more projects exist.
type Page struct {
	Items []Project
	Next  *PagePosition
}
