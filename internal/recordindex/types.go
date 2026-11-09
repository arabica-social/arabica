package recordindex

import (
	"encoding/json"
	"errors"
)

const MaxRecordBytes = 1 << 20
const MaxPageSize = 200

var ErrCursorExpired = errors.New("record index cursor expired")
var ErrInvalidCursor = errors.New("invalid record index cursor")

type Record struct {
	DID        string          `json:"did"`
	Collection string          `json:"collection"`
	RKey       string          `json:"rkey"`
	CID        string          `json:"cid,omitempty"`
	Rev        string          `json:"rev"`
	Action     string          `json:"action"`
	Live       bool            `json:"live"`
	Value      json.RawMessage `json:"record,omitempty"`
}

func (r Record) URI() string {
	return "at://" + r.DID + "/" + r.Collection + "/" + r.RKey
}

type SnapshotPage struct {
	Records []Record `json:"records"`
	Cursor  string   `json:"cursor"`
	Next    string   `json:"next,omitempty"`
}

type Change struct {
	Position int64  `json:"position"`
	Record   Record `json:"record"`
}

type ChangesPage struct {
	Changes []Change `json:"changes"`
	Cursor  string   `json:"cursor"`
	HasMore bool     `json:"has_more"`
}
