// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: 2026 The TierPlan Authors

package release

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"regexp"
	"strings"
	"unicode"

	"github.com/regclient/regclient/types/errs"
)

// Why a round failed (D-23). The list is closed: it is the list the last_error_code column of
// release_check_state is checked against, and the UI has a sentence for each.
const (
	// CodeRegistryUnreachable is a request that got no answer, or an answer that the registry cannot
	// serve now.
	CodeRegistryUnreachable = "registry_unreachable"
	// CodeRegistryRefused is a registry that says no.
	CodeRegistryRefused = "registry_refused"
	// CodeRateLimited is a registry that asked to be left alone, now or before.
	CodeRateLimited = "rate_limited"
	// CodeUnexpectedAnswer is an answer that cannot be read or cannot be right, and why a round failed
	// when nothing more is known about it.
	CodeUnexpectedAnswer = "unexpected_answer"
	// CodeTrustRootUnavailable is that there is nothing to judge a signature with.
	CodeTrustRootUnavailable = "trust_root_unavailable"
	// CodeTimedOut is a request or a round that took too long.
	CodeTimedOut = "timed_out"
)

// reasonCodes are all of them.
var reasonCodes = []string{
	CodeRegistryUnreachable, CodeRegistryRefused, CodeRateLimited,
	CodeUnexpectedAnswer, CodeTrustRootUnavailable, CodeTimedOut,
}

// reasonOf says why a round that ended with err failed. It is empty when err is nil and when it is no
// failure at all: the check was off, or the round was cancelled (D-20). A reason is never a verdict on
// a release, so a fault on the way to one is never told as a bad signature.
//
// What the errors alone cannot tell, Service.codeOf does.
func reasonOf(err error) string {
	var (
		timeout net.Error
		request *url.Error
		socket  *net.OpError
		lookup  *net.DNSError
		syntax  *json.SyntaxError
	)
	switch {
	case err == nil, errors.Is(err, ErrOff), errors.Is(err, context.Canceled), errors.Is(err, errs.ErrCanceled):
		return ""
	case errors.Is(err, ErrNoTrustRoot):
		return CodeTrustRootUnavailable
	case errors.Is(err, ErrRateLimited), errors.Is(err, errs.ErrHTTPRateLimit):
		return CodeRateLimited
	// A redirect off the list, which cannot be followed, or an answer that does not end.
	case errors.Is(err, ErrRefused), errors.Is(err, errs.ErrHTTPRedirectRefused), errors.Is(err, errAnswerTooLarge):
		return CodeUnexpectedAnswer
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded),
		errors.As(err, &timeout) && timeout.Timeout():
		return CodeTimedOut
	// Before the status errors: regclient calls any failure to get a token "unauthorized".
	case errors.As(err, &request), errors.As(err, &socket), errors.As(err, &lookup):
		return CodeRegistryUnreachable
	case errors.As(err, &syntax), errors.Is(err, io.ErrUnexpectedEOF):
		return CodeUnexpectedAnswer
	case errors.Is(err, errs.ErrHTTPUnauthorized):
		return CodeRegistryRefused
	}
	return CodeUnexpectedAnswer
}

// maxLogText is the most of an error's text that goes to the log.
const maxLogText = 512

var (
	urlUser  = regexp.MustCompile(`//[^\s/"@]*@`)
	urlQuery = regexp.MustCompile(`\?(?:[^\s"\\]|\\.)*`) // in quotes a quote is written \"
)

// logText is what the log is told of an error on the way to an answer or of reading one. A library can
// quote what it was sent in it: a whole page, or the address a request was sent on to, whose query is the
// signature of a download. So it is one line of maxLogText at most, without the user name and the query of
// a URL. What regclient quotes of an answer comes last in its text, where the cut falls.
func logText(err error) string {
	text := urlQuery.ReplaceAllString(urlUser.ReplaceAllString(err.Error(), "//"), "?…")
	text = strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, text)
	if len(text) > maxLogText {
		text = strings.ToValidUTF8(text[:maxLogText], "") + "…"
	}
	return text
}
