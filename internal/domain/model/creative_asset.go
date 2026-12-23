// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import (
	"encoding/json"
	"time"
)

// Creative-asset MIME types. These mirror the CHECK constraint on
// creative_assets.mime_type (migrations 000028, 000057, 000059 and 000067) and the upload contract's Enum.
// All must move together: each is the same allow-list enforced at a different layer
// (contract decode, handler validation, database).
const (
	// MimeTypePNG is the verified content type of a PNG upload.
	MimeTypePNG = "image/png"
	// MimeTypeJPEG is the verified content type of a JPEG upload.
	MimeTypeJPEG = "image/jpeg"
	// MimeTypeMP4 is the verified content type of an MP4 video upload (#586). Only an X
	// campaign (twitterConfig.videoAssetId, #564), a LinkedIn video variant
	// (linkedInConfig.variants[].videoAssetId, #586), a Reddit video post
	// (redditConfig.videoAssetId, #549) and a Meta video variant
	// (metaConfig.variants[].videoAssetId, #550) consume it; every image consumer refuses an
	// asset of this type.
	MimeTypeMP4 = "video/mp4"
	// MimeTypePDF is the verified content type of a PDF document upload (#665). Only a LinkedIn
	// document ad (linkedInConfig.documentAssetId) consumes it; every image and video consumer
	// refuses an asset of this type.
	MimeTypePDF = "application/pdf"
	// MimeTypeSRT is the verified content type of an SRT caption file upload (#1068). Only a
	// LinkedIn video variant's captions (linkedInConfig.variants[].captionsAssetId) consume it;
	// every image, video and document consumer refuses an asset of this type.
	MimeTypeSRT = "application/x-subrip"
)

// IsImageMimeType reports whether mimeType is one an image slot accepts (PNG or JPEG). Every
// image consumer refuses anything else — a video or a document — before any platform request.
func IsImageMimeType(mimeType string) bool {
	return mimeType == MimeTypePNG || mimeType == MimeTypeJPEG
}

// AssetKindPhrase names what a stored asset of mimeType is, for a refusal ("a video", "a PDF
// document", "an image"); anything unknown is "of an unsupported type".
func AssetKindPhrase(mimeType string) string {
	switch mimeType {
	case MimeTypeMP4:
		return "a video"
	case MimeTypePDF:
		return "a PDF document"
	case MimeTypeSRT:
		return "an SRT caption file"
	case MimeTypePNG, MimeTypeJPEG:
		return "an image"
	}
	return "of an unsupported type"
}

// Creative-asset roles (#716). A role says what an uploaded image is FOR, so the asset plan
// (internal/creative) keeps a logo in logo slots and an ad image out of them. These mirror the
// CHECK constraint on creative_assets.role (migration 000063) and the upload contract's Enum.
// The empty string is UNSET (NULL in the table): the asset fills ad-image slots by shape but
// never a logo slot (#772), so only a logo-role asset covers a logo.
const (
	// CreativeAssetRoleLogo marks a logo: eligible only for a slot the catalog marks Logo.
	CreativeAssetRoleLogo = "logo"
	// CreativeAssetRoleImage marks an ad image: never eligible for a logo slot.
	CreativeAssetRoleImage = "image"
)

// IsCreativeAssetRole reports whether role is a value creative_assets.role accepts. The empty
// string (unset) is not a role; callers that allow "unset" test for it before calling this.
func IsCreativeAssetRole(role string) bool {
	return role == CreativeAssetRoleLogo || role == CreativeAssetRoleImage
}

// Per-brief creative-asset quota. Both ceilings apply, and neither is redundant: a count
// cap alone still admits that many maximum-sized images (100 × 30 MiB = 3 GiB of BYTEA in
// one brief), and a byte cap alone still admits unboundedly many tiny ones, each of which
// costs a row and a plan entry rather than storage. See GitHub issue #171 — before this,
// nothing bounded a brief's library at all: dedupe on (brief_id, checksum) refuses only an
// identical re-upload, and there is no prune path for an archived brief's assets.
//
// The two VALUES are a stated assumption, not a product decision — #171 leaves the limit,
// the scope and the error shape open, and Misha owns the call. They are placed here, in
// the domain, because both the repository (which enforces them) and the service (which
// publishes them on the asset list) must read the same numbers; a duplicated literal in
// either layer would let the published quota drift from the enforced one.
const (
	// MaxCreativeAssetsPerBrief is how many assets one brief may hold. A folder upload of a
	// full campaign's media is tens of files, so this leaves room for several rounds of it.
	MaxCreativeAssetsPerBrief = 100
	// MaxCreativeAssetBytesPerBrief is the total stored bytes one brief may hold. 512 MiB is
	// comfortably above a realistic library (100 assets averaging 5 MiB) while staying far
	// below the 3 GiB the count cap alone would permit.
	MaxCreativeAssetBytesPerBrief int64 = 512 << 20
)

// CreativeAsset is an uploaded image, subordinate to a brief, that a Meta ad creative
// references by id. It holds the SOURCE BYTES, not a platform handle: Meta's image_hash
// is per-ad-account and only resolvable at dispatch, so the bytes must survive the gap
// between upload and campaign create. A brief may accumulate several assets over time.
//
// It is INSERT-ONLY, with ONE exception. The bytes are immutable once stored, so there is no
// Version or Updated* field (unlike Brief / Campaign / CampaignAudience). A re-upload of
// identical bytes to the same brief is resolved by the (BriefID, Checksum) uniqueness — the
// store returns the existing asset — rather than by mutating a row. The exception is Role: a
// re-upload that carries a role FILLS a role that is still unset, and never changes one that is
// set (#716). No other column of a stored asset ever changes.
type CreativeAsset struct {
	ID        string
	ProjectID string
	BriefID   string
	// MimeType is the VERIFIED type, sniffed from Bytes by the upload handler rather than
	// trusted from the client's declared header. One of MimeTypePNG / MimeTypeJPEG.
	MimeType string
	// ByteSize is len(Bytes), stored explicitly so callers and metrics can read the size
	// without loading the bytes.
	ByteSize int64
	// Checksum is the lowercase-hex SHA-256 of Bytes: the dedupe key within a brief and the
	// idempotency key the Meta client uses to avoid re-uploading the same image to an account.
	Checksum string
	// Width and Height are the image's pixel dimensions, read from its header by the upload
	// handler (image.DecodeConfig) and persisted alongside the bytes so that every later
	// reader — the per-platform slot classifier above all — gets an image's shape without
	// detoasting and re-decoding a blob of up to 30 MiB.
	//
	// They are a PAIR and are either both set or both zero. Zero means UNKNOWN, not 0x0: it is
	// what an asset stored before this service recorded dimensions reads back as (migration
	// 000047 added the columns nullable precisely so those rows stay valid). A reader must
	// treat the zero pair as "cannot be classified" rather than as a tiny image, which would
	// report every pre-existing asset as failing every slot minimum.
	Width  int
	Height int
	// Role is CreativeAssetRoleLogo, CreativeAssetRoleImage or empty for UNSET (NULL in the
	// table). The asset plan reads it: a logo fills only logo slots, an image never fills one,
	// and an unset asset fills ad-image slots by shape but never a logo slot (#772). It is the one column a re-upload may write,
	// and only while it is unset — see the type doc.
	Role string
	// Bytes is the raw image. It is not a secret (unlike connection credentials) and is
	// stored in Postgres as BYTEA in plaintext.
	Bytes []byte
	// CreatedBy names whoever uploaded the asset. Nil means "not recorded" — an
	// unauthenticated write — never "nobody".
	CreatedBy json.RawMessage
	CreatedAt time.Time
}
