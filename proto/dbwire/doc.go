// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package dbwire is the contract for sending the vulnerability DB from the server
// to an agent: the frames of the DB stream, the error codes, and the contract
// between the agent and the scanner wrapper that receives and installs the DB.
// The server, the agent and the scanner wrapper are built from different
// modules, so everything they must agree on lives here. Standard library only.
//
// The DB stream is the server-opened stream of kind wire.StreamKindDB (0x05).
// Every frame on it is a 4-byte big-endian length followed by a body. A control
// frame body is one JSON object whose "t" field names the frame type. A db_chunk
// frame body is binary: a marker byte 0x00, an 8-byte big-endian offset and up to
// MaxChunkBytes of raw blob bytes, so a 140 MiB DB is never base64-inflated.
//
// The order of a sync is:
//
//	server: db_offer
//	agent:  db_have, or db_err
//	server: zero or more db_chunk, then db_end
//	agent:  db_installed
//
// db_cancel may come from either side at any point; the agent keeps its .part
// file so a later sync resumes. A db_err ends the stream with a code. The agent
// decides what it lacks: when it already holds the offered build, it says so in
// db_have and the server sends nothing more.
//
// Frozen for all of 0.x once the golden files of plan 31-07 land: change no field
// name, type or meaning, and add only optional fields. A receiver ignores a field
// it does not know, but an unknown frame type ends the stream: bytes after a
// skipped frame could not be trusted to stay in step.
//
// This package never imports proto/wire. The hello facts live in wire, the DB
// stream lives here, and a change to one cannot break the other.
package dbwire
