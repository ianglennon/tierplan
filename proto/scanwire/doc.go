// SPDX-License-Identifier: AGPL-3.0-or-later
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

// Package scanwire is the contract for scanning an image on an agent's host: the
// frames of the scan stream, the error codes, the normalised report, and the
// two stderr lines the scanner wrapper prints. The server, the agent and the
// scanner wrapper are built from different modules, so everything they must agree
// on lives here. Standard library only.
//
// The scan stream is the server-opened stream of kind wire.StreamKindScan (0x04).
// Every frame on it is a 4-byte big-endian length followed by one JSON object
// whose "t" field names the frame type. There are six frame types: scan_request,
// scan_accepted, scan_progress, scan_result, scan_off and scan_off_result.
//
// Frozen for all of 0.x once the golden files of plan 30-05 land: change no field
// name, type or meaning, and add only optional fields. A change an agent in the
// field cannot follow needs a protocol version and a fallback. A receiver ignores
// a frame whose "t" it does not know and a field it does not know, so an optional
// field can be added without a protocol change.
//
// A scan never ends as "clean" by silence. A ScanResult carries either a report,
// whose Analysable field says honestly whether anything could be analysed, or an
// error code; it never carries neither.
//
// This package never imports proto/wire. The hello facts live in wire, the scan
// stream lives here, and a change to one cannot break the other.
package scanwire
