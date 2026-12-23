// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"bytes"
	"errors"
	"fmt"
	"unicode/utf8"
)

// Video captions (#1068, LC8 part 2). A video variant may name a stored SRT caption file
// (CreativeVariant.CaptionsAssetID, resolved by the dispatcher into CampaignInput.VideoCaptions).
// Captions belong to the video upload, exactly as the thumbnail does (#1044): every variant
// sharing a video names the same file or none, initializeUpload sends "uploadCaptions": true and
// must answer with value.captionsUploadUrl ("URL for uploading captions. This value is present
// only if initializeUploadRequest.uploadCaptions is true"), checked like every part URL before any
// byte is sent, and the file is PUT there as application/octet-stream AFTER the parts (and the
// thumbnail) and BEFORE finalizeUpload, so a failed caption upload leaves the video unfinalized:
// never AVAILABLE, never referenced. LinkedIn takes one SRT file per video and supports English
// captions only, so no language is sent or accepted. Neither sample response shows
// captionsUploadUrl, so the key and the ordering are the documented shape, still to be confirmed
// by the probe on #1068.

// MaxVideoCaptionsBytes is the largest stored SRT file sent as a video's captions (#1068). A
// local bound: an SRT for a 30-minute video is tens of kilobytes, and no LinkedIn limit is
// published, so this refuses only a file that cannot be a caption track.
const MaxVideoCaptionsBytes = 1_000_000

// ErrVideoCaptionsInvalid marks a caption file that is not a usable SRT track. Permanent for the
// file.
var ErrVideoCaptionsInvalid = errors.New("linkedin-ads: the video captions are not a usable SRT file")

// CaptionsUpload is a stored SRT caption file, as the dispatcher hands it to the client. Data is
// the file's bytes; it is never logged.
type CaptionsUpload struct {
	Data []byte
}

// ValidateCaptionsSRT reports whether data is a structurally valid SRT caption file: UTF-8 (a
// leading BOM allowed) with no NUL byte, at most MaxVideoCaptionsBytes, and one or more cues, each
// a positive numeric index line, a timing line (HH:MM:SS,mmm --> HH:MM:SS,mmm, hours of two or
// three digits, optionally followed by position settings) whose end is after its start, and at
// least one non-blank text line. Cues are separated by blank lines; CRLF and LF line endings are
// both accepted. The bytes are never quoted in the error. The creative-asset upload applies it to
// every application/x-subrip upload, and the LinkedIn video paths again before any byte is sent.
//
// It walks the bytes in place, keeping only the current cue's state, so a valid file allocates
// nothing however many lines it has: the upload's admission charge covers the file and the
// request, not a parse that grows with the line count (#1068 review).
func ValidateCaptionsSRT(data []byte) error {
	if len(data) > MaxVideoCaptionsBytes {
		return fmt.Errorf("%w: the file is %d bytes; at most %d", ErrVideoCaptionsInvalid, len(data), MaxVideoCaptionsBytes)
	}
	data = bytes.TrimPrefix(data, []byte("\xEF\xBB\xBF"))
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return fmt.Errorf("%w: the file is not UTF-8 text", ErrVideoCaptionsInvalid)
	}
	cues := 0        // cues started so far; the current one is number cues
	lines := 0       // non-blank lines of the current cue, 0 between cues
	hasText := false // the current cue has a text line
	endCue := func() error {
		switch {
		case lines == 0:
			return nil
		case lines < 3:
			return fmt.Errorf("%w: cue %d needs an index, a timing line and text", ErrVideoCaptionsInvalid, cues)
		case !hasText:
			return fmt.Errorf("%w: cue %d has no text", ErrVideoCaptionsInvalid, cues)
		}
		return nil
	}
	for rest := data; ; {
		line := rest
		nl := bytes.IndexByte(rest, '\n')
		if nl >= 0 {
			line, rest = rest[:nl], rest[nl+1:]
		}
		trimmed := bytes.TrimSpace(line)
		switch {
		case len(trimmed) == 0:
			if err := endCue(); err != nil {
				return err
			}
			lines, hasText = 0, false
		case lines == 0:
			cues++
			if !srtIndex(trimmed) {
				return fmt.Errorf("%w: cue %d does not start with a positive index", ErrVideoCaptionsInvalid, cues)
			}
			lines++
		case lines == 1:
			start, end, ok := srtTiming(trimmed)
			if !ok {
				return fmt.Errorf("%w: cue %d has no HH:MM:SS,mmm --> HH:MM:SS,mmm timing line", ErrVideoCaptionsInvalid, cues)
			}
			if start >= end {
				return fmt.Errorf("%w: cue %d ends before it starts", ErrVideoCaptionsInvalid, cues)
			}
			lines++
		default:
			hasText = true
			lines++
		}
		if nl < 0 {
			break
		}
	}
	if err := endCue(); err != nil {
		return err
	}
	if cues == 0 {
		return fmt.Errorf("%w: the file has no cues", ErrVideoCaptionsInvalid)
	}
	return nil
}

// srtIndex reports whether b is a cue index: ASCII digits, not all zero (a positive integer).
func srtIndex(b []byte) bool {
	nonZero := false
	for _, c := range b {
		if c < '0' || c > '9' {
			return false
		}
		nonZero = nonZero || c != '0'
	}
	return nonZero
}

// srtArrow separates a timing line's two timestamps.
var srtArrow = []byte(" --> ")

// srtTiming parses an SRT timing line, "HH:MM:SS,mmm --> HH:MM:SS,mmm" optionally followed by a
// space or tab and position settings, returning both timestamps in milliseconds.
func srtTiming(b []byte) (start, end int64, ok bool) {
	start, b, ok = srtTimestamp(b)
	if !ok || !bytes.HasPrefix(b, srtArrow) {
		return 0, 0, false
	}
	end, b, ok = srtTimestamp(b[len(srtArrow):])
	if !ok || (len(b) > 0 && b[0] != ' ' && b[0] != '\t') {
		return 0, 0, false
	}
	return start, end, true
}

// srtTimestamp parses one HH:MM:SS,mmm at the start of b (hours of two or three digits, minutes
// and seconds below 60), returning it in milliseconds and the bytes after it. Every part is at
// most three digits, so nothing can overflow.
func srtTimestamp(b []byte) (ms int64, rest []byte, ok bool) {
	hourDigits := 2
	if len(b) > 2 && b[2] >= '0' && b[2] <= '9' {
		hourDigits = 3
	}
	h, b, ok := srtDigits(b, hourDigits, ':')
	if !ok {
		return 0, nil, false
	}
	m, b, ok := srtDigits(b, 2, ':')
	if !ok || m > 59 {
		return 0, nil, false
	}
	s, b, ok := srtDigits(b, 2, ',')
	if !ok || s > 59 {
		return 0, nil, false
	}
	milli, b, ok := srtDigits(b, 3, 0)
	if !ok {
		return 0, nil, false
	}
	return ((h*60+m)*60+s)*1000 + milli, b, true
}

// srtDigits reads exactly n ASCII digits at the start of b, then the separator sep unless sep is 0,
// returning the value and the bytes after them.
func srtDigits(b []byte, n int, sep byte) (int64, []byte, bool) {
	if len(b) < n {
		return 0, nil, false
	}
	var v int64
	for _, c := range b[:n] {
		if c < '0' || c > '9' {
			return 0, nil, false
		}
		v = v*10 + int64(c-'0')
	}
	b = b[n:]
	if sep != 0 {
		if len(b) == 0 || b[0] != sep {
			return 0, nil, false
		}
		b = b[1:]
	}
	return v, b, true
}
