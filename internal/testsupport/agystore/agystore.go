// Package agystore writes throwaway Antigravity conversation stores for
// tests: SQLite files with agy's tables and protobuf blobs in the shape
// agy writes, holding only the fields the spend reader reads.
package agystore

import (
	"database/sql"
	"encoding/binary"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

// Usage is one generation's tokens. ID, when set, is the generation's id
// (field 11), which ties a step's copy to its generation.
type Usage struct {
	ModelID                           int
	Input, Cached, CacheWrite, Output int64
	ID                                string
}

// Generation is a gen_metadata row.
type Generation struct {
	Idx     int
	ModelID int
	Model   string // display name, such as "Gemini 4 Neon"; empty for none
	At      time.Time
	Usage   Usage
	Retries []Usage
}

// Step is a steps row whose metadata carries usage.
type Step struct {
	Idx     int
	ModelID int
	Model   string
	At      time.Time
	Usage   Usage
}

func varint(v uint64) []byte { return binary.AppendUvarint(nil, v) }

func number(field int, v uint64) []byte {
	return append(varint(uint64(field)<<3), varint(v)...)
}

func bytesField(field int, b []byte) []byte {
	out := append(varint(uint64(field)<<3|2), varint(uint64(len(b)))...)
	return append(out, b...)
}

func message(parts ...[]byte) []byte {
	var out []byte
	for _, part := range parts {
		out = append(out, part...)
	}
	return out
}

func timestamp(at time.Time) []byte {
	return message(number(1, uint64(at.Unix())), number(2, uint64(at.Nanosecond())))
}

func usage(u Usage) []byte {
	parts := [][]byte{number(1, uint64(u.ModelID)), number(2, uint64(u.Input)), number(3, uint64(u.Output)), number(4, uint64(u.CacheWrite)), number(5, uint64(u.Cached))}
	if u.ID != "" {
		parts = append(parts, bytesField(11, []byte(u.ID)))
	}
	return message(parts...)
}

// GenerationBlob is gen_metadata.data for g.
func GenerationBlob(g Generation) []byte {
	parts := [][]byte{number(3, uint64(g.ModelID)), bytesField(4, usage(g.Usage)), bytesField(9, bytesField(4, timestamp(g.At)))}
	if g.Model != "" {
		parts = append(parts, bytesField(19, []byte(g.Model)))
	}
	for _, retry := range g.Retries {
		parts = append(parts, bytesField(17, bytesField(2, usage(retry))))
	}
	return bytesField(1, message(parts...))
}

// StepBlob is steps.metadata for s.
func StepBlob(s Step) []byte {
	model := [][]byte{number(1, uint64(s.ModelID))}
	if s.Model != "" {
		model = append(model, bytesField(12, []byte(s.Model)))
	}
	return message(bytesField(24, message(model...)), bytesField(9, usage(s.Usage)), bytesField(8, timestamp(s.At)))
}

// Write makes a conversation store at path.
func Write(path string, generations []Generation, steps []Step) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	defer db.Close()
	for _, stmt := range []string{
		"CREATE TABLE gen_metadata (idx INTEGER PRIMARY KEY, data BLOB)",
		"CREATE TABLE steps (idx INTEGER PRIMARY KEY, data BLOB, metadata BLOB)",
		"CREATE TABLE trajectory_metadata_blob (data BLOB)",
	} {
		if _, err := db.Exec(stmt); err != nil {
			return err
		}
	}
	for _, g := range generations {
		if _, err := db.Exec("INSERT INTO gen_metadata (idx, data) VALUES (?, ?)", g.Idx, GenerationBlob(g)); err != nil {
			return err
		}
	}
	for _, s := range steps {
		if _, err := db.Exec("INSERT INTO steps (idx, data, metadata) VALUES (?, ?, ?)", s.Idx, []byte("step"), StepBlob(s)); err != nil {
			return err
		}
	}
	return nil
}

// WriteIndex makes a database that is not a conversation store, as agy's
// conversation_summaries.db.
func WriteIndex(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.Exec("CREATE TABLE summaries (id TEXT, data BLOB)")
	return err
}
