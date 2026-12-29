// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package conversiondata holds the rules every Conversions API send shares (#1211, #1213): what a hash, a page
// address and a visitor's IP address must look like before one leaves this service. CheckHash also guards who is put on
// or taken off a Reddit customer list (#1214). No error holds a value.
package conversiondata

import (
	"errors"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"
)

// SourceURLMax is this service's cap on a page address, in characters.
const SourceURLMax = 2000

// HashPattern is a SHA-256 hash as 64 lower-case hex characters.
const HashPattern = `^[0-9a-f]{64}$`

// EmptyHash is the SHA-256 hash of an empty text.
const EmptyHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

var hashRE = regexp.MustCompile(HashPattern)

// CheckHash refuses anything but a SHA-256 hash, and the hash of an empty text. Its error is a rule to put after a
// field's name.
func CheckHash(h string) error {
	if !hashRE.MatchString(h) {
		return errors.New("must be a SHA-256 hash of 64 lower-case hex characters; never send the plain value")
	}
	if h == EmptyHash {
		return errors.New("is the hash of an empty text; omit it instead")
	}
	return nil
}

// ValidSourceURL accepts a plain page address. A query or fragment is refused because it can carry an email address
// or a token. The decoded path is checked for the same, encoded.
func ValidSourceURL(s string) bool {
	if s == "" || utf8.RuneCountInString(s) > SourceURLMax || strings.ContainsAny(s, "?#") {
		return false
	}
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Hostname() != "" && u.User == nil && !strings.ContainsAny(u.Path, "@?#")
}

// ValidVisitorIP accepts a public IPv4 or IPv6 address.
func ValidVisitorIP(s string) bool {
	ip, err := netip.ParseAddr(s)
	return err == nil && ip.Zone() == "" && ip.IsGlobalUnicast() && !ip.IsPrivate()
}
