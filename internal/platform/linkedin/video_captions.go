// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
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

// srtTimingRE is an SRT cue's timing line: HH:MM:SS,mmm --> HH:MM:SS,mmm, optionally followed by
// position settings, which LinkedIn may ignore. Hours are two or three digits, so no timestamp can
// overflow srtMillis.
var srtTimingRE = regexp.MustCompile(`^(\d{2,3}):([0-5]\d):([0-5]\d),(\d{3}) --> (\d{2,3}):([0-5]\d):([0-5]\d),(\d{3})(?:[ \t].*)?$`)

// ValidateCaptionsSRT reports whether data is a structurally valid SRT caption file: UTF-8 (a
// leading BOM allowed) with no NUL byte, at most MaxVideoCaptionsBytes, and one or more cues, each
// a positive numeric index line, a timing line whose end is after its start, and at least one
// non-blank text line. Cues are separated by blank lines; CRLF and LF line endings are both
// accepted. The bytes are never quoted in the error. The creative-asset upload applies it to
// every application/x-subrip upload, and the LinkedIn video paths again before any byte is sent.
func ValidateCaptionsSRT(data []byte) error {
	if len(data) > MaxVideoCaptionsBytes {
		return fmt.Errorf("%w: the file is %d bytes; at most %d", ErrVideoCaptionsInvalid, len(data), MaxVideoCaptionsBytes)
	}
	data = bytes.TrimPrefix(data, []byte("\xEF\xBB\xBF"))
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return fmt.Errorf("%w: the file is not UTF-8 text", ErrVideoCaptionsInvalid)
	}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	cues := 0
	var block []string
	check := func() error {
		if len(block) == 0 {
			return nil
		}
		cues++
		if len(block) < 3 {
			return fmt.Errorf("%w: cue %d needs an index, a timing line and text", ErrVideoCaptionsInvalid, cues)
		}
		if n, err := strconv.Atoi(strings.TrimSpace(block[0])); err != nil || n < 1 {
			return fmt.Errorf("%w: cue %d does not start with a positive index", ErrVideoCaptionsInvalid, cues)
		}
		m := srtTimingRE.FindStringSubmatch(strings.TrimSpace(block[1]))
		if m == nil {
			return fmt.Errorf("%w: cue %d has no HH:MM:SS,mmm --> HH:MM:SS,mmm timing line", ErrVideoCaptionsInvalid, cues)
		}
		if srtMillis(m[1:5]) >= srtMillis(m[5:9]) {
			return fmt.Errorf("%w: cue %d ends before it starts", ErrVideoCaptionsInvalid, cues)
		}
		for _, l := range block[2:] {
			if strings.TrimSpace(l) != "" {
				return nil
			}
		}
		return fmt.Errorf("%w: cue %d has no text", ErrVideoCaptionsInvalid, cues)
	}
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) == "" {
			if err := check(); err != nil {
				return err
			}
			block = block[:0]
			continue
		}
		block = append(block, line)
	}
	if err := check(); err != nil {
		return err
	}
	if cues == 0 {
		return fmt.Errorf("%w: the file has no cues", ErrVideoCaptionsInvalid)
	}
	return nil
}

// srtMillis is an SRT timestamp's [hours, minutes, seconds, millis] as milliseconds. srtTimingRE has
// already bounded every part to at most three digits, so ParseInt cannot fail and nothing overflows.
func srtMillis(p []string) int64 {
	var parts [4]int64
	for i, s := range p {
		parts[i], _ = strconv.ParseInt(s, 10, 64)
	}
	return ((parts[0]*60+parts[1])*60+parts[2])*1000 + parts[3]
}
