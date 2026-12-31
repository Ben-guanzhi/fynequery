package main

// Connection display metadata (badges, tag colors, grouping). The connection
// model, persistence and dialing live in internal/connstore (no Fyne imports).

import (
	"fmt"

	"fynequery/db"
	"fynequery/internal/connstore"
)

type Connection = connstore.Connection

func configDir() string                         { return connstore.ConfigDir() }
func loadConnections() ([]Connection, error)    { return connstore.Load() }
func dialConn(c Connection) (db.Session, error) { return connstore.Dial(c) }
func upsertConnection(c Connection) error       { return connstore.Upsert(c) }
func deleteConnection(name string) error        { return connstore.Delete(name) }
func saveConnections(conns []Connection) error  { return connstore.Save(conns) }
func connectionsPath() string                   { return connstore.ConnectionsPath() }

// ---- display metadata ------------------------------------------------------

// DBType carries the badge look for a driver.
type DBType struct {
	Name   string
	Code   string
	Color  string
	Light  bool
	Driver string
}

var dbTypeStyles = map[string]struct {
	Code  string
	Color string
	Light bool
}{
	"mysql":    {Code: "My", Color: "#F5A623"},
	"postgres": {Code: "Pg", Color: "#1B2A4A"},
	"mssql":    {Code: "MS", Color: "#5BC0DE", Light: true},
	"oracle":   {Code: "Or", Color: "#C74634"},
	"sqlite":   {Code: "SL", Color: "#0F80CC", Light: true},
	"redis":    {Code: "Rd", Color: "#D82C20"},
}

var fallbackColors = []string{"#2F7BD9", "#3E8E8E", "#8E44AD", "#E8862E", "#16A085", "#B03A2E"}

// dbTypeFor builds badge metadata from a registered driver.
func dbTypeFor(info db.DriverInfo) DBType {
	if s, ok := dbTypeStyles[info.Code]; ok {
		return DBType{Name: info.Name, Code: s.Code, Color: s.Color, Light: s.Light, Driver: info.Code}
	}
	code := []rune(info.Name)
	if len(code) >= 2 {
		code = code[:2]
	}
	color := fallbackColors[0]
	if len(info.Code) > 0 {
		sum := 0
		for _, r := range info.Code {
			sum += int(r)
		}
		color = fallbackColors[sum%len(fallbackColors)]
	}
	return DBType{Name: info.Name, Code: string(code), Color: color, Driver: info.Code}
}

func dbTypeByDriver(driverCode string) DBType {
	if d, ok := db.Driver(driverCode); ok {
		return dbTypeFor(d.Info())
	}
	return DBType{Name: driverCode, Code: "?", Color: "#9E9E9E", Light: true, Driver: driverCode}
}

var statusColorPresets = connstore.StatusColorPresets
var statusColorNames = connstore.StatusColorNames

// tagColor picks a stable chip color for a tag label.
func tagColor(label string) string {
	if label == "loc" {
		return "#4CAF50"
	}
	if label == "tes" {
		return "#9C27B0"
	}
	sum := 0
	for _, r := range label {
		sum += int(r)
	}
	return fallbackColors[sum%len(fallbackColors)]
}

// Tag is a small colored chip shown next to a connection name.
type Tag struct {
	Label string
	Color string
}

func tagsFor(c Connection) []Tag {
	out := make([]Tag, 0, len(c.Tags))
	for _, l := range c.Tags {
		out = append(out, Tag{Label: l, Color: tagColor(l)})
	}
	return out
}

// connHostLine renders the secondary line under a connection name (redacted
// in privacy mode so shared screens never show where the server lives).
func connHostLine(c Connection) string {
	t := dbTypeByDriver(c.Driver)
	if c.Host == "" {
		return fmt.Sprintf("%s · %s", t.Name, maskedPart(c.Database))
	}
	return fmt.Sprintf("%s · %s:%s · %s",
		t.Name, maskedPart(c.Host), maskedPart(c.Port), maskedPart(c.Database))
}

// ConnGroup is a group of connections in the welcome list.
type ConnGroup struct {
	Name  string
	Color string
	Conns []Connection
}

var groupColors = []string{"#2F7BD9", "#E8862E", "#3E8E8E", "#8E44AD", "#16A085"}

// groupConnections buckets saved connections by their group field, keeping
// insertion order.
func groupConnections(conns []Connection) []ConnGroup {
	var order []string
	buckets := map[string][]Connection{}
	for _, c := range conns {
		g := c.Group
		if g == "" {
			g = "Others"
		}
		if _, seen := buckets[g]; !seen {
			order = append(order, g)
		}
		buckets[g] = append(buckets[g], c)
	}
	out := make([]ConnGroup, 0, len(order))
	for i, g := range order {
		out = append(out, ConnGroup{
			Name:  g,
			Color: groupColors[i%len(groupColors)],
			Conns: buckets[g],
		})
	}
	return out
}
