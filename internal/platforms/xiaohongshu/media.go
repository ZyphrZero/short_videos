package xiaohongshu

import (
	"bytes"
	"cmp"
	"encoding/json"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/jiuhunwl/short_videos/internal/contract"
)

var (
	reHex32          = regexp.MustCompile(`^[a-fA-F0-9]{32}$`)
	reDigitsOnly     = regexp.MustCompile(`^\d+$`)
	reWatermarkToken = regexp.MustCompile(`(?i)(?:^|[_/\-.])(?:wm|watermark)(?:$|[_/\-.])`)
	reXHSTopicMarkup = regexp.MustCompile(`#([^#\r\n]+?)\[话题\]#`)
	reXHSUserMarkup  = regexp.MustCompile(`@([^@\r\n]+?)\[用户\]#`)
	reHashtagOnlyLn  = regexp.MustCompile(`^(?:\s*#[^\s#]+)+\s*$`)
)

type parseOptions struct {
	quality            string // "original" (default), "compatibility", "4k", "2k", "1080p", "720p", "480p", "360p"
	codec              string // "auto" (default), "h264", "h265"
	imageFormat        string // "jpg" (default), "original", "png", "webp", "avif"
	includeComments    bool
	resolveRedID       bool
	probeSize          bool
	extraCommentsJSON  json.RawMessage
	commentSourceLabel string
}

type resolvedImage struct {
	token      string
	topURL     string
	coverJPG   string
	origURL    string
	previewURL string
	signedURL  string
	width      int
	height     int
	candidates []ImageCandidate
}

type imageSlot struct {
	img         resolvedImage
	liveStreams []StreamCandidate
}

func formatNoteMedia(
	note *xhsNote,
	commentsRaw json.RawMessage,
	fallbackNoteID string,
	canonicalURL string,
	xsec xsecPair,
	detectedURLCount int,
	opts parseOptions,
) *contract.MediaData {
	if note == nil {
		return nil
	}
	media := contract.NewMediaData()

	rawNoteType := strings.ToLower(note.Type.trim())
	noteType := rawNoteType
	if noteType == "normal" || noteType == "" {
		noteType = contract.MediaTypeImage
	}

	noteID := firstNonEmpty(note.resolvedID(), fallbackNoteID)
	media.Title = note.Title.trim()
	media.Desc = note.Desc.trim()

	authorUID := firstNonEmpty(note.User.UserID.trim(), note.User.UserID2.trim())
	authorAvatar := toHTTPS(firstNonEmpty(note.User.Avatar.trim(), note.User.Image.trim(), note.User.Images.trim(), note.User.ImageB.trim()))
	media.Author = contract.Author{
		Name:   firstNonEmpty(note.User.Nickname.trim(), note.User.NickName.trim()),
		ID:     authorUID,
		Avatar: authorAvatar,
	}

	media.CreateTime = int64(note.Time)
	if media.CreateTime <= 0 {
		media.CreateTime = int64(note.LastUpdateTime)
	}
	media.Music = extractNoteMusic(note)

	// Populate rich `data.extra` fields.
	if noteID != "" {
		media.Extra["note_id"] = noteID
	}
	if rawNoteType != "" {
		media.Extra["raw_note_type"] = rawNoteType
	}
	if canonicalURL != "" {
		media.Extra["canonical_url"] = canonicalURL
		if u, err := url.Parse(canonicalURL); err == nil && u.Hostname() != "" {
			media.Extra["source_domain"] = strings.ToLower(u.Hostname())
		}
	}
	effToken := firstNonEmpty(xsec.Token, note.XsecToken.trim())
	effSource := firstNonEmpty(xsec.Source, note.XsecSource.trim())
	if effToken != "" {
		media.Extra["xsec_token"] = effToken
	}
	if effSource != "" {
		media.Extra["xsec_source"] = effSource
	}
	if redID := firstNonEmpty(note.User.RedID.trim(), note.User.RedID2.trim()); redID != "" {
		media.Extra["author_red_id"] = redID
		media.Extra["author_red_id_status"] = "embedded"
	}
	if loc := note.IPLocation.trim(); loc != "" {
		media.Extra["ip_location"] = loc
	}
	if lastUpd := contract.NormalizeUnixSeconds(int64(note.LastUpdateTime)); lastUpd > 0 {
		media.Extra["last_update_time"] = lastUpd
		media.Extra["update_time"] = contract.FormatPublishTime(lastUpd)
	}
	tags := extractNoteTags(note.TagList)
	if cw := buildCopywritingInfo(media.Title, media.Desc, tags); cw != nil {
		media.Extra["copywriting"] = cw
		if len(cw.Tags) > 0 {
			tags = cw.Tags
		}
	}
	if len(tags) > 0 {
		media.Extra["tags"] = tags
	}
	if stats, ok := buildXHSStats(note.InteractInfo); ok {
		media.Extra["statistics"] = stats
	}
	if detectedURLCount > 1 {
		media.Extra["detected_url_count"] = detectedURLCount
	}

	// Resolve all imageList items and any paired Live Photo video streams.
	rawImages := note.resolvedImages()
	slots := make([]imageSlot, 0, len(rawImages))
	for _, item := range rawImages {
		ri := buildResolvedImage(item, opts.imageFormat)
		ls := collectLivePhotoStreams(item, opts)
		if ri.topURL == "" && len(ls) == 0 {
			continue
		}
		slots = append(slots, imageSlot{
			img:         ri,
			liveStreams: ls,
		})
	}

	coverInfo := resolveNoteCover(note, slots, opts.imageFormat)
	// Per finalized contract (#10.1): top-level `data.cover` ALWAYS outputs browser-safe JPG.
	media.Cover = coverInfo.coverJPG

	mainVideoStreams, noteDurationSec := collectMainVideoStreams(note.Video, opts)
	hasMainVideo := len(mainVideoStreams) > 0

	var mediaItems []UnifiedMediaItem
	nextIdx := 0
	allWatermarkedOnly := false

	// Branch 1: Primary video note (`note.Type == "video"` with valid main video streams).
	// Never discard the main video even if `imageList` also carries a cover or hybrid Live Photo!
	if noteType == contract.MediaTypeVideo && hasMainVideo {
		chosen := mainVideoStreams[0]
		allWatermarkedOnly = chosen.Watermarked

		media.Type = contract.MediaTypeVideo
		media.URL = chosen.URL
		media.Quality = chosen.Quality
		media.Size = chosen.Size
		if chosen.DurationMS > 0 {
			media.Duration = contract.DurationMillis(chosen.DurationMS)
		} else if noteDurationSec > 0 {
			media.Duration = contract.DurationSeconds(noteDurationSec)
		} else {
			for _, cand := range mainVideoStreams {
				if cand.DurationMS > 0 {
					media.Duration = contract.DurationMillis(cand.DurationMS)
					break
				}
			}
		}
		if backups := buildVideoBackups(mainVideoStreams); len(backups) > 0 {
			media.VideoBackup = backups
		}
		media.Images = []string{}
		media.LivePhoto = []contract.LivePhotoItem{}

		// MediaItem 0: primary video (with cover preview & display dimensions for waterfall pre-layout).
		dispW, dispH := chosen.Width, chosen.Height
		if dispW <= 0 || dispH <= 0 {
			for _, cand := range mainVideoStreams {
				if cand.Width > 0 && cand.Height > 0 {
					dispW, dispH = cand.Width, cand.Height
					break
				}
			}
		}
		if (dispW <= 0 || dispH <= 0) && coverInfo.width > 0 && coverInfo.height > 0 {
			dispW, dispH = coverInfo.width, coverInfo.height
		}
		vidFileID := ""
		if note.Video != nil {
			vidFileID = cleanObjectKey(firstNonEmpty(
				func() string {
					if note.Video.Consumer != nil {
						return note.Video.Consumer.OriginVideoKey.trim()
					}
					return ""
				}(),
				note.Video.OriginVideoKey.trim(),
			))
		}
		mediaItems = append(mediaItems, UnifiedMediaItem{
			ID:              makeMediaItemID(noteID, "vid", 0),
			Index:           nextIdx,
			Kind:            "video",
			FileID:          vidFileID,
			Width:           dispW,
			Height:          dispH,
			PreviewURL:      coverInfo.previewURL,
			OriginalURL:     coverInfo.origURL,
			ImageCandidates: coverInfo.candidates,
			VideoCandidates: mainVideoStreams,
		})
		nextIdx++

		// Preserve static cover (`kind: "cover"`) and any hybrid Live Photos (`kind: "live_photo"`) in `extra.media_items`!
		for i, sl := range slots {
			if len(sl.liveStreams) > 0 {
				mediaItems = append(mediaItems, UnifiedMediaItem{
					ID:              makeMediaItemID(noteID, "live", i),
					Index:           nextIdx,
					Kind:            "live_photo",
					FileID:          sl.img.token,
					Width:           sl.img.width,
					Height:          sl.img.height,
					PreviewURL:      sl.img.previewURL,
					OriginalURL:     sl.img.origURL,
					ImageCandidates: sl.img.candidates,
					VideoCandidates: sl.liveStreams,
				})
				nextIdx++
			} else if sl.img.topURL != "" {
				mediaItems = append(mediaItems, UnifiedMediaItem{
					ID:              makeMediaItemID(noteID, "cov", i),
					Index:           nextIdx,
					Kind:            "cover",
					FileID:          sl.img.token,
					Width:           sl.img.width,
					Height:          sl.img.height,
					PreviewURL:      sl.img.previewURL,
					OriginalURL:     sl.img.origURL,
					ImageCandidates: sl.img.candidates,
				})
				nextIdx++
			}
		}
	} else {
		// Branch 2: Image-atlas or Live Photo note.
		var topImages []string
		var topLive []contract.LivePhotoItem
		hasAnyLive := false
		allLiveWatermarked := true

		for i, sl := range slots {
			if sl.img.topURL != "" {
				topImages = append(topImages, sl.img.topURL)
			}
			if len(sl.liveStreams) > 0 {
				hasAnyLive = true
				bestLive := sl.liveStreams[0]
				if !bestLive.Watermarked {
					allLiveWatermarked = false
				}
				topLive = append(topLive, contract.LivePhotoItem{
					Image: sl.img.topURL,
					Video: bestLive.URL,
				})
				mediaItems = append(mediaItems, UnifiedMediaItem{
					ID:              makeMediaItemID(noteID, "live", i),
					Index:           nextIdx,
					Kind:            "live_photo",
					FileID:          sl.img.token,
					Width:           sl.img.width,
					Height:          sl.img.height,
					PreviewURL:      sl.img.previewURL,
					OriginalURL:     sl.img.origURL,
					ImageCandidates: sl.img.candidates,
					VideoCandidates: sl.liveStreams,
				})
				nextIdx++
			} else if sl.img.topURL != "" {
				mediaItems = append(mediaItems, UnifiedMediaItem{
					ID:              makeMediaItemID(noteID, "img", i),
					Index:           nextIdx,
					Kind:            "image",
					FileID:          sl.img.token,
					Width:           sl.img.width,
					Height:          sl.img.height,
					PreviewURL:      sl.img.previewURL,
					OriginalURL:     sl.img.origURL,
					ImageCandidates: sl.img.candidates,
				})
				nextIdx++
			}
		}

		if len(topImages) == 0 && len(topLive) == 0 {
			if media.Title == "" && media.Desc == "" {
				return nil
			}
			media.Type = contract.MediaTypeImage
			media.Images = []string{}
		}
		if hasAnyLive {
			media.Type = contract.MediaTypeLive
			media.Images = topImages
			media.LivePhoto = topLive
			allWatermarkedOnly = allLiveWatermarked
		} else {
			media.Type = contract.MediaTypeImage
			media.Images = topImages
		}
		if media.Cover == "" && len(slots) > 0 {
			media.Cover = slots[0].img.coverJPG
		}
	}

	if allWatermarkedOnly {
		media.Extra["has_watermarked_fallback_only"] = true
	}

	// Optional comment images, comment Live Photos, and comment videos (`include_comments=1` or `comments_data`)
	// strictly converged into `extra.media_items` without polluting top-level `data.images` / `data.live_photo`.
	if opts.includeComments {
		cmtItems, cmtRecords, cmtStatus := extractCommentMediaAndRecords(commentsRaw, noteID, nextIdx, opts)
		mediaItems = append(mediaItems, cmtItems...)
		media.Extra["comment_status"] = cmtStatus
		if len(cmtRecords) > 0 {
			media.Extra["comments"] = cmtRecords
		}
	}

	if len(mediaItems) > 0 {
		media.Extra["media_items"] = mediaItems
	}
	return media
}

func makeMediaItemID(noteID, kind string, idx int) string {
	if noteID == "" {
		return kind + "_" + strconv.Itoa(idx)
	}
	return noteID + "_" + kind + "_" + strconv.Itoa(idx)
}

// --- Lossless Multi-Directory Image De-Watermarking & Candidate Generation ---

func buildResolvedImage(img xhsImageItem, requestedFormat string) resolvedImage {
	if img.URL.trim() == "" && img.OriginURL.trim() == "" && img.OriginURL2.trim() == "" &&
		img.URLDefault.trim() == "" && img.URLDefault2.trim() == "" &&
		img.URLPre.trim() == "" && img.URLPre2.trim() == "" &&
		img.FileID.trim() == "" && img.FileID2.trim() == "" &&
		img.TraceID.trim() == "" && img.TraceID2.trim() == "" &&
		len(img.resolvedInfoList()) == 0 {
		if img.LivePhoto.Image != nil {
			img = *img.LivePhoto.Image
		} else if img.LivePhoto2.Image != nil {
			img = *img.LivePhoto2.Image
		}
	}

	var dftSceneURL, prvSceneURL string
	var sceneW, sceneH int
	for _, info := range img.resolvedInfoList() {
		scene := strings.ToUpper(firstNonEmpty(info.ImageScene.trim(), info.ImageScene2.trim()))
		u := sanitizeGluedURL(info.URL.trim())
		if u == "" {
			continue
		}
		if scene == "WB_DFT" && dftSceneURL == "" {
			dftSceneURL = u
			sceneW, sceneH = int(info.Width), int(info.Height)
		} else if scene == "WB_PRV" && prvSceneURL == "" {
			prvSceneURL = u
		}
	}

	originURL := sanitizeGluedURL(firstNonEmpty(img.OriginURL.trim(), img.OriginURL2.trim()))
	urlDefault := sanitizeGluedURL(firstNonEmpty(img.URLDefault.trim(), img.URLDefault2.trim()))
	urlMain := sanitizeGluedURL(img.URL.trim())
	urlPre := sanitizeGluedURL(firstNonEmpty(img.URLPre.trim(), img.URLPre2.trim()))
	fileID := firstNonEmpty(img.FileID.trim(), img.FileID2.trim())
	traceID := firstNonEmpty(img.TraceID.trim(), img.TraceID2.trim())

	signedSource := toHTTPS(firstNonEmpty(originURL, urlDefault, dftSceneURL, urlMain, urlPre, prvSceneURL))
	token := extractXHSImageToken(fileID, traceID, originURL, urlDefault, dftSceneURL, urlMain, urlPre)

	w, h := int(img.Width), int(img.Height)
	if (w <= 0 || h <= 0) && sceneW > 0 && sceneH > 0 {
		w, h = sceneW, sceneH
	}

	return assembleImageVariants(token, signedSource, toHTTPS(urlPre), toHTTPS(prvSceneURL), w, h, requestedFormat)
}

func resolveNoteCover(note *xhsNote, slots []imageSlot, requestedFormat string) resolvedImage {
	if len(slots) > 0 && slots[0].img.coverJPG != "" {
		return slots[0].img
	}
	if note.Video != nil && note.Video.Image != nil {
		fid := firstNonEmpty(note.Video.Image.ThumbnailFileID.trim(), note.Video.Image.ThumbnailFileID2.trim())
		if tok := extractXHSImageToken(fid, ""); tok != "" {
			return assembleImageVariants(tok, "", "", "", 0, 0, requestedFormat)
		}
	}
	if note.Cover != nil {
		urlDef := sanitizeGluedURL(note.Cover.URLDefault.trim())
		urlPre := sanitizeGluedURL(note.Cover.URLPre.trim())
		urlMain := sanitizeGluedURL(note.Cover.URL.trim())
		signed := toHTTPS(firstNonEmpty(urlDef, urlMain, urlPre))
		tok := extractXHSImageToken(note.Cover.FileID.trim(), note.Cover.TraceID.trim(), urlDef, urlMain, urlPre)
		if tok != "" || signed != "" {
			return assembleImageVariants(tok, signed, toHTTPS(urlPre), "", int(note.Cover.Width), int(note.Cover.Height), requestedFormat)
		}
	}
	return resolvedImage{}
}

func assembleImageVariants(token, signedSource, urlPre, prvSceneURL string, width, height int, requestedFormat string) resolvedImage {
	var out resolvedImage
	out.token = token
	out.signedURL = signedSource
	out.width = width
	out.height = height

	normFmt := normalizeImageFormat(requestedFormat)
	ciFmt := "jpg"
	if normFmt != "original" && normFmt != "" {
		ciFmt = normFmt
	}

	if token != "" {
		out.origURL = "https://sns-img-bd.xhscdn.com/" + token
		out.coverJPG = "https://ci.xiaohongshu.com/" + token + "?imageView2/2/w/0/format/jpg"
		ciTargetURL := "https://ci.xiaohongshu.com/" + token + "?imageView2/2/w/0/format/" + ciFmt

		if normFmt == "original" {
			out.topURL = out.origURL
		} else {
			out.topURL = ciTargetURL
		}

		// Per finalized contract (#10.3): preview_url prioritizes native SSR signed `urlPre` -> `WB_PRV` -> `ci w/540 jpg` -> `urlDefault`.
		ciPreview := "https://ci.xiaohongshu.com/" + token + "?imageView2/2/w/540/format/jpg"
		out.previewURL = firstNonEmpty(urlPre, prvSceneURL, ciPreview, signedSource)

		// Per finalized contract (#10.1): `image_candidates` always places `sns-img-bd` lossless original first,
		// followed by `ci` transcoded URL and the signed webpage source URL fallback.
		seen := make(map[string]bool, 3)
		addCand := func(c ImageCandidate) {
			if c.URL == "" || seen[c.URL] {
				return
			}
			seen[c.URL] = true
			out.candidates = append(out.candidates, c)
		}
		addCand(ImageCandidate{
			URL:      out.origURL,
			CDN:      "sns-img-bd",
			Format:   "auto",
			Original: true,
		})
		addCand(ImageCandidate{
			URL:      ciTargetURL,
			CDN:      "ci",
			Format:   ciFmt,
			Original: false,
		})
		if signedSource != "" {
			addCand(ImageCandidate{
				URL:      signedSource,
				CDN:      "source",
				Original: false,
				Signed:   true,
			})
		}
		return out
	}

	// Fallback when no token could be extracted (e.g. non-standard external image URL).
	out.topURL = signedSource
	out.coverJPG = signedSource
	out.previewURL = firstNonEmpty(urlPre, prvSceneURL, signedSource)
	if signedSource != "" {
		out.candidates = []ImageCandidate{
			{
				URL:      signedSource,
				CDN:      "source",
				Original: false,
				Signed:   true,
			},
		}
	}
	return out
}

func normalizeImageFormat(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "original", "raw":
		return "original"
	case "png":
		return "png"
	case "webp":
		return "webp"
	case "avif":
		return "avif"
	default:
		// Both empty, "jpg", "jpeg", and "auto" default to browser-safe "jpg" on top-level 3.0 fields.
		return "jpg"
	}
}

// extractXHSImageToken extracts the complete multi-directory object storage key (preserving prefixes
// like `c/notes_pre_post/...`, `110/0/...`, `oss-sg/notes_pre_post/...`, `spectrum/...`, `notes_uhdr/...`)
// by prioritizing authoritative `fileId`/`traceId` before stripping temporary `/<timestamp>/<hash>/` headers and `!<style>` tails.
func extractXHSImageToken(fileID, traceID string, rawURLs ...string) string {
	for _, rawKey := range []string{fileID, traceID} {
		k := strings.TrimSpace(rawKey)
		if k == "" {
			continue
		}
		if strings.Contains(k, "://") || strings.HasPrefix(k, "//") {
			if tok := extractTokenFromImageURL(k); tok != "" {
				return tok
			}
			continue
		}
		if cleaned := cleanObjectKey(k); cleaned != "" {
			return cleaned
		}
	}
	for _, rawURL := range rawURLs {
		if tok := extractTokenFromImageURL(rawURL); tok != "" {
			return tok
		}
	}
	return ""
}

func cleanObjectKey(key string) string {
	key = strings.TrimSpace(key)
	if bang := strings.IndexByte(key, '!'); bang >= 0 {
		key = key[:bang]
	}
	if q := strings.IndexByte(key, '?'); q >= 0 {
		key = key[:q]
	}
	key = strings.Trim(key, "/")
	if key == "" || strings.Contains(key, "..") {
		return ""
	}
	return key
}

func extractTokenFromImageURL(raw string) string {
	raw = sanitizeGluedURL(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(toHTTPS(raw))
	if err != nil || u.Hostname() == "" || u.User != nil {
		return ""
	}
	if !strings.EqualFold(u.Scheme, "https") && !strings.EqualFold(u.Scheme, "http") {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if !isXHSImageCDNHost(host) {
		return ""
	}

	pathStr := strings.Trim(u.Path, "/")
	if bang := strings.IndexByte(pathStr, '!'); bang >= 0 {
		pathStr = pathStr[:bang]
	}
	pathStr = strings.Trim(pathStr, "/")
	if pathStr == "" || strings.Contains(pathStr, "..") {
		return ""
	}

	// Direct object-key hosts (`ci.xiaohongshu.com`, `ci.rednote.com`, `sns-img-*`) carry the exact key as their path.
	if strings.HasPrefix(host, "ci.") || strings.Contains(host, "sns-img-") {
		return pathStr
	}

	// Signed delivery hosts (`sns-webpic-*`, `sns-web-*`, etc.) prepend `/<timestamp_digits>/<32hex_or_route_hash>/` before the full object key.
	parts := strings.Split(pathStr, "/")
	if len(parts) >= 3 && reDigitsOnly.MatchString(parts[0]) &&
		(reHex32.MatchString(parts[1]) || strings.Contains(host, "webpic")) {
		return strings.Join(parts[2:], "/")
	}

	return pathStr
}

func isXHSImageCDNHost(host string) bool {
	return strings.HasSuffix(host, ".xhscdn.com") ||
		host == "xhscdn.com" ||
		strings.HasSuffix(host, ".xiaohongshu.com") ||
		strings.HasSuffix(host, ".rednotecdn.com") ||
		host == "rednotecdn.com" ||
		strings.HasSuffix(host, ".rednote.com")
}

func sanitizeGluedURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	lower := strings.ToLower(raw)
	if strings.Contains(lower, "3http") && !strings.HasPrefix(lower, "http") {
		idx := strings.Index(lower, "3http")
		rest := "http" + raw[idx+5:]
		if nextIdx := strings.Index(strings.ToLower(rest), "3http"); nextIdx > 0 {
			rest = rest[:nextIdx]
		}
		return strings.TrimSpace(rest)
	}
	return raw
}

// processXHSImageURL retains backward-compatible single-URL cleaning using the lossless multi-directory token extractor.
func processXHSImageURL(raw string) string {
	cleaned := sanitizeGluedURL(raw)
	if cleaned == "" {
		return ""
	}
	if tok := extractTokenFromImageURL(cleaned); tok != "" {
		return "https://ci.xiaohongshu.com/" + tok + "?imageView2/2/w/0/format/jpg"
	}
	return toHTTPS(cleaned)
}

// --- Anti-Watermark Video & Live Photo Stream Selection Engine ---

func collectMainVideoStreams(v *xhsVideo, opts parseOptions) ([]StreamCandidate, float64) {
	if v == nil {
		return nil, 0
	}

	var noteDurSec float64
	if v.Media != nil && v.Media.Video != nil && v.Media.Video.Duration > 0 {
		noteDurSec = float64(v.Media.Video.Duration)
	} else if v.Capa != nil && v.Capa.Duration > 0 {
		noteDurSec = float64(v.Capa.Duration)
	}
	if noteDurSec >= 10000 {
		noteDurSec /= 1000.0
	}

	var candidates []StreamCandidate
	seenPrimary := make(map[string]bool)

	// 1. Real lossless `originVideoKey` (never fabricated from videoId/traceId, empty BackupURLs, nil pointer metadata).
	rawOriginKey := ""
	if v.Consumer != nil {
		rawOriginKey = v.Consumer.OriginVideoKey.trim()
	}
	if rawOriginKey == "" {
		rawOriginKey = v.OriginVideoKey.trim()
	}
	if originKey := cleanObjectKey(rawOriginKey); originKey != "" {
		origURL := "https://sns-video-bd.xhscdn.com/" + originKey
		seenPrimary[origURL] = true
		var origDurMS int64
		if noteDurSec > 0 {
			origDurMS = int64(math.Round(noteDurSec * 1000))
		}
		candidates = append(candidates, StreamCandidate{
			URL:         origURL,
			BackupURLs:  []string{},
			Codec:       "",
			Format:      inferFormatFromPathOnly(originKey),
			Quality:     "original",
			QualityType: contract.QualityTypeOriginal,
			DurationMS:  origDurMS,
			Original:    true,
			Watermarked: false,
		})
	}

	// 2. Transcoded multi-codec streams from both `video.media.stream` and `video.stream`.
	var maps []*xhsStreamMap
	if v.Media != nil && v.Media.Stream != nil {
		maps = append(maps, v.Media.Stream)
	}
	if v.Stream != nil {
		maps = append(maps, v.Stream)
	}

	transcoded := extractStreamCandidatesFromMaps(maps, noteDurSec, seenPrimary)
	candidates = append(candidates, transcoded...)

	sortStreamCandidates(candidates, opts, false)
	return candidates, noteDurSec
}

func collectLivePhotoStreams(img xhsImageItem, opts parseOptions) []StreamCandidate {
	var maps []*xhsStreamMap
	if img.Stream != nil {
		maps = append(maps, img.Stream)
	}
	if img.LivePhoto.Stream != nil {
		maps = append(maps, img.LivePhoto.Stream)
	}
	if img.LivePhoto2.Stream != nil {
		maps = append(maps, img.LivePhoto2.Stream)
	}

	var directURLs []string
	for _, rawVI := range []json.RawMessage{img.VideoInfo, img.VideoInfo2} {
		if sm, viURL := parseEmbeddedVideoInfo(rawVI); sm != nil || viURL != "" {
			if sm != nil {
				maps = append(maps, sm)
			}
			if viURL != "" {
				directURLs = append(directURLs, viURL)
			}
		}
	}
	if img.LivePhoto.VideoURL != "" {
		directURLs = append(directURLs, img.LivePhoto.VideoURL)
	}
	if img.LivePhoto2.VideoURL != "" {
		directURLs = append(directURLs, img.LivePhoto2.VideoURL)
	}

	seen := make(map[string]bool)
	candidates := extractStreamCandidatesFromMaps(maps, 0, seen)

	for _, rawDirect := range directURLs {
		if directURL := toHTTPS(rawDirect); directURL != "" && !seen[directURL] {
			seen[directURL] = true
			candidates = append(candidates, StreamCandidate{
				URL:         directURL,
				BackupURLs:  []string{},
				Codec:       "",
				Format:      inferStreamFormat("", directURL, true),
				Watermarked: isWatermarkedStream(0, "", directURL),
			})
		}
	}

	sortStreamCandidates(candidates, opts, true)
	return candidates
}

// parseEmbeddedVideoInfo decodes `videoInfo` / `video_info`, which Xiaohongshu Web/H5 encodes either as a
// JSON-serialized string (`"{\"stream\":{\"h264\":[...],\"EF4\":[...]}}"`) or an inline JSON object.
func parseEmbeddedVideoInfo(raw json.RawMessage) (*xhsStreamMap, string) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, ""
	}
	if trimmed[0] == '"' {
		var inner string
		if err := json.Unmarshal(trimmed, &inner); err != nil {
			return nil, ""
		}
		trimmed = bytes.TrimSpace([]byte(inner))
	}
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, ""
	}
	var holder struct {
		Stream *xhsStreamMap `json:"stream"`
		Media  *struct {
			Stream *xhsStreamMap `json:"stream"`
		} `json:"media"`
		URL        flexString `json:"url"`
		MasterURL  flexString `json:"masterUrl"`
		MasterURL2 flexString `json:"master_url"`
	}
	if err := json.Unmarshal(trimmed, &holder); err != nil {
		return nil, ""
	}
	sm := holder.Stream
	if sm == nil && holder.Media != nil {
		sm = holder.Media.Stream
	}
	if sm == nil {
		var directMap xhsStreamMap
		if json.Unmarshal(trimmed, &directMap) == nil && directMap.hasAny() {
			sm = &directMap
		}
	}
	u := firstNonEmpty(holder.MasterURL.trim(), holder.MasterURL2.trim(), holder.URL.trim())
	return sm, u
}

func extractStreamCandidatesFromMaps(maps []*xhsStreamMap, refDurationSec float64, seenPrimary map[string]bool) []StreamCandidate {
	var rawItems []xhsStreamItem
	appendList := func(items []xhsStreamItem, key string) {
		for _, it := range items {
			it.CodecKey = key
			rawItems = append(rawItems, it)
		}
	}
	for _, sm := range maps {
		if sm == nil {
			continue
		}
		appendList(sm.H265, "h265")
		appendList(sm.EF5, "h265")
		appendList(sm.EF5Lo, "h265")
		appendList(sm.H264, "h264")
		appendList(sm.EF4, "h264")
		appendList(sm.EF4Lo, "h264")
		appendList(sm.H266, "h266")
		appendList(sm.AV1, "av1")
	}

	var out []StreamCandidate
	for _, st := range rawItems {
		allURLs := make([]string, 0, 1+len(st.BackupURLs)+len(st.BackupURLs2))
		for _, uRaw := range []string{st.MasterURL.trim(), st.MasterURL2.trim(), st.URL.trim()} {
			if u := toHTTPS(uRaw); u != "" && !slices.Contains(allURLs, u) {
				allURLs = append(allURLs, u)
			}
		}
		for _, buRaw := range st.BackupURLs {
			if u := toHTTPS(buRaw.trim()); u != "" && !slices.Contains(allURLs, u) {
				allURLs = append(allURLs, u)
			}
		}
		for _, buRaw := range st.BackupURLs2 {
			if u := toHTTPS(buRaw.trim()); u != "" && !slices.Contains(allURLs, u) {
				allURLs = append(allURLs, u)
			}
		}
		if len(allURLs) == 0 {
			continue
		}

		primaryURL := allURLs[0]
		if seenPrimary[primaryURL] {
			continue
		}
		seenPrimary[primaryURL] = true

		backups := make([]string, 0, len(allURLs)-1)
		for _, bu := range allURLs[1:] {
			backups = append(backups, bu)
		}

		rawVideoCodec := firstNonEmpty(st.VideoCodec.trim(), st.VideoCodec2.trim())
		codec := normalizeStreamCodec(rawVideoCodec, st.CodecKey)
		fmtName := inferStreamFormat(st.Format.trim(), primaryURL, true)
		w, h := int(st.Width), int(st.Height)
		rawQualType := firstNonEmpty(st.QualityType.trim(), st.QualityType2.trim())
		qLabel := normalizeXHSQuality(rawQualType, w, h)
		qType := contract.InferQualityType(qLabel, w, h)

		br := firstPositiveInt64(int64(st.AvgBitrate), int64(st.AvgBitrate2), int64(st.VideoBitrate), int64(st.VideoBitrate2))
		audioBR := firstPositiveInt64(int64(st.AudioBitrate), int64(st.AudioBitrate2))
		sz := int64(st.Size)
		if sz < 0 {
			sz = 0
		}
		vidDur := float64(st.VideoDuration)
		if vidDur == 0 {
			vidDur = float64(st.VideoDuration2)
		}
		durMS := normalizeStreamDurationMS(float64(st.Duration), vidDur, refDurationSec, sz, br)
		fps := float64(st.FPS)
		if fps < 0 || math.IsNaN(fps) || math.IsInf(fps, 0) {
			fps = 0
		}
		estFrames := 0
		if durMS > 0 && fps > 0 {
			estFrames = int(math.Round(float64(durMS) * fps / 1000.0))
		}

		streamType := int(st.StreamType)
		if streamType == 0 {
			streamType = int(st.StreamType2)
		}
		streamDesc := firstNonEmpty(st.StreamDesc.trim(), st.StreamDesc2.trim())
		audioCh := st.AudioChannels
		if audioCh == nil {
			audioCh = st.AudioChannels2
		}
		hdrTp := st.HDRType
		if hdrTp == nil {
			hdrTp = st.HDRType2
		}

		cand := StreamCandidate{
			URL:             primaryURL,
			BackupURLs:      backups,
			Codec:           codec,
			Format:          fmtName,
			Quality:         qLabel,
			QualityType:     qType,
			Width:           w,
			Height:          h,
			BitRate:         br,
			AudioBitRate:    audioBR,
			Size:            sz,
			SizeLabel:       contract.FormatSize(sz),
			DurationMS:      durMS,
			FPS:             fps,
			EstimatedFrames: estFrames,
			Rotate:          flexInt64ToIntPtr(st.Rotate),
			AudioChannels:   flexInt64ToIntPtr(audioCh),
			HDRType:         flexInt64ToIntPtr(hdrTp),
			StreamType:      streamType,
			StreamDesc:      streamDesc,
			Original:        false,
			Watermarked:     isWatermarkedStream(streamType, streamDesc, primaryURL),
		}
		out = append(out, cand)
	}
	return out
}

func firstPositiveInt64(vals ...int64) int64 {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

func sortStreamCandidates(candidates []StreamCandidate, opts parseOptions, isLivePhoto bool) {
	if len(candidates) <= 1 {
		return
	}
	reqQual := strings.ToLower(strings.TrimSpace(opts.quality))
	reqCodec := strings.ToLower(strings.TrimSpace(opts.codec))
	wantCompat := reqQual == "compatibility" || reqCodec == "h264"
	wantH265 := reqCodec == "h265"
	specificTier := reqQual != "" && reqQual != "original" && reqQual != "原画" && reqQual != "compatibility"

	tierMatch := func(c StreamCandidate) int {
		if !specificTier {
			return 0
		}
		if strings.EqualFold(c.Quality, reqQual) {
			return 1
		}
		return 0
	}

	codecRank := func(c StreamCandidate) int {
		if wantCompat {
			// Android Motion Photo / compatibility preference: SDR H.264 MP4 first.
			if c.Codec == "h264" && c.Format != "mov" && (c.HDRType == nil || *c.HDRType == 0) {
				return 0
			}
			if c.Codec == "h264" {
				return 1
			}
			if c.Codec == "h265" {
				return 2
			}
			if c.Original {
				return 3
			}
			return 4
		}
		if wantH265 {
			if c.Codec == "h265" {
				return 0
			}
			if c.Original {
				return 1
			}
			if c.Codec == "h264" {
				return 2
			}
			return 3
		}
		if isLivePhoto {
			// For Live Photo default (`auto`): prioritize Original -> H.265 -> H.264, demoting AV1/H.266
			// which fail passthrough remuxing on iOS AVAssetWriter and Android MotionPhoto extractors.
			switch {
			case c.Original:
				return 0
			case c.Codec == "h265":
				return 1
			case c.Codec == "h264":
				return 2
			default:
				return 3
			}
		}
		// Main video default (`quality=original`, `codec=auto`):
		// Lossless `originVideoKey` first (unless specificTier requested), then H.265 -> H.266/AV1 -> H.264.
		switch {
		case c.Original && !specificTier:
			return 0
		case c.Codec == "h265":
			return 1
		case c.Codec == "h266", c.Codec == "av1":
			return 2
		case c.Codec == "h264":
			return 3
		default:
			return 4
		}
	}

	slices.SortStableFunc(candidates, func(a, b StreamCandidate) int {
		// 1. Non-watermarked streams ALWAYS outrank known watermarked streams (e.g. 259 / 309 / WEB_LIVEPHOTO_19).
		if a.Watermarked != b.Watermarked {
			if !a.Watermarked {
				return -1
			}
			return 1
		}
		// 2. Explicit resolution tier match when caller requested e.g. `quality=720p`.
		if c := cmp.Compare(tierMatch(b), tierMatch(a)); c != 0 {
			return c
		}
		// 3. Original / Codec preference rank.
		if c := cmp.Compare(codecRank(a), codecRank(b)); c != 0 {
			return c
		}
		// 4. Higher bitrate, then higher pixel area.
		if c := cmp.Compare(b.BitRate, a.BitRate); c != 0 {
			return c
		}
		areaA := int64(a.Width) * int64(a.Height)
		areaB := int64(b.Width) * int64(b.Height)
		return cmp.Compare(areaB, areaA)
	})
}

func buildVideoBackups(candidates []StreamCandidate) []contract.VideoBackupItem {
	var backups []contract.VideoBackupItem
	seen := make(map[string]bool)

	add := func(u string, c StreamCandidate) {
		if u == "" || seen[u] {
			return
		}
		seen[u] = true
		fmtName := c.Format
		if fmtName == "" {
			fmtName = "mp4"
		}
		label := firstNonEmpty(c.Quality, c.Codec, "original")
		item := contract.VideoBackupItem{
			Label:       label,
			Quality:     firstNonEmpty(c.Quality, label),
			URL:         u,
			BitRate:     c.BitRate,
			Width:       c.Width,
			Height:      c.Height,
			Format:      fmtName,
			Codec:       c.Codec,
			QualityType: c.QualityType,
			GearName:    c.StreamDesc,
			Size:        c.Size,
		}
		item.Normalize()
		backups = append(backups, item)
	}

	for _, c := range candidates {
		add(c.URL, c)
		for _, bu := range c.BackupURLs {
			add(bu, c)
		}
	}

	if len(backups) <= 1 {
		return nil
	}
	return backups
}

func isWatermarkedStream(streamType int, streamDesc, rawURL string) bool {
	if streamType == 19 || streamType == 259 || streamType == 309 {
		return true
	}
	desc := strings.TrimSpace(streamDesc)
	if strings.EqualFold(desc, "WEB_LIVEPHOTO_19") {
		return true
	}
	if desc != "" && reWatermarkToken.MatchString(desc) {
		return true
	}
	if u, err := url.Parse(rawURL); err == nil && u.Path != "" {
		lowerPath := strings.ToLower(u.Path)
		if strings.Contains(lowerPath, "_wm.") || strings.Contains(lowerPath, "/watermark/") || strings.HasSuffix(lowerPath, "_19.mp4") {
			return true
		}
	}
	return false
}

func normalizeStreamCodec(videoCodec, fallbackKey string) string {
	for _, raw := range []string{videoCodec, fallbackKey} {
		lower := strings.ToLower(strings.TrimSpace(raw))
		switch {
		case strings.Contains(lower, "265") || strings.Contains(lower, "hevc") || strings.Contains(lower, "hev1") || strings.Contains(lower, "hvc1"):
			return "h265"
		case strings.Contains(lower, "264") || strings.Contains(lower, "avc"):
			return "h264"
		case strings.Contains(lower, "266") || strings.Contains(lower, "vvc"):
			return "h266"
		case strings.Contains(lower, "av1") || strings.Contains(lower, "av01"):
			return "av1"
		}
	}
	return strings.ToLower(strings.TrimSpace(fallbackKey))
}

func inferFormatFromPathOnly(pathOrURL string) string {
	p := strings.ToLower(strings.TrimSpace(pathOrURL))
	if u, err := url.Parse(p); err == nil && u.Path != "" {
		p = u.Path
	}
	switch {
	case strings.HasSuffix(p, ".mov") || strings.HasSuffix(p, ".qt"):
		return "mov"
	case strings.HasSuffix(p, ".mp4") || strings.HasSuffix(p, ".m4v"):
		return "mp4"
	case strings.HasSuffix(p, ".webm"):
		return "webm"
	default:
		return ""
	}
}

func inferStreamFormat(rawFormat, rawURL string, defaultMP4 bool) string {
	lower := strings.ToLower(strings.TrimSpace(rawFormat))
	switch lower {
	case "mov", "quicktime", "video/quicktime":
		return "mov"
	case "mp4", "m4v", "video/mp4":
		return "mp4"
	case "webm", "video/webm":
		return "webm"
	}
	if fromPath := inferFormatFromPathOnly(rawURL); fromPath != "" {
		return fromPath
	}
	if defaultMP4 {
		return "mp4"
	}
	return ""
}

func normalizeStreamDurationMS(dur1, dur2, refSec float64, sizeBytes, bitRate int64) int64 {
	raw := dur1
	if raw <= 0 {
		raw = dur2
	}
	if raw <= 0 || math.IsNaN(raw) || math.IsInf(raw, 0) {
		if refSec > 0 {
			return int64(math.Round(refSec * 1000))
		}
		return 0
	}
	// Cross-check against work-level seconds duration to prevent misinterpreting second-unit fields as milliseconds.
	if refSec >= 2 && refSec < 7200 && math.Abs(raw-refSec) <= 1.5 {
		return int64(math.Round(raw * 1000))
	}
	if refSec <= 0 && raw < 100 && sizeBytes > 500_000 && bitRate > 200_000 {
		estSec := float64(sizeBytes*8) / float64(bitRate)
		if estSec >= 2 && math.Abs(raw-estSec) <= math.Max(2.0, estSec*0.35) {
			return int64(math.Round(raw * 1000))
		}
	}
	return int64(math.Round(raw))
}

func flexInt64ToIntPtr(p *flexInt64) *int {
	if p == nil {
		return nil
	}
	v := int(*p)
	return &v
}

func normalizeXHSQuality(raw string, width, height int) string {
	upper := strings.ToUpper(strings.TrimSpace(raw))
	switch {
	case strings.Contains(upper, "4K") || strings.Contains(upper, "2160"):
		return "4K"
	case strings.Contains(upper, "2K") || strings.Contains(upper, "1440"):
		return "2K"
	case strings.Contains(upper, "1080") || upper == "HD":
		return "1080p"
	case strings.Contains(upper, "720"):
		return "720p"
	case strings.Contains(upper, "540") || strings.Contains(upper, "480"):
		return "480p"
	case strings.Contains(upper, "360"):
		return "360p"
	}

	shortSide := width
	if height > 0 && (shortSide == 0 || height < shortSide) {
		shortSide = height
	}
	switch {
	case shortSide >= 2160:
		return "4K"
	case shortSide >= 1440:
		return "2K"
	case shortSide >= 1080:
		return "1080p"
	case shortSide >= 720:
		return "720p"
	case shortSide >= 480:
		return "480p"
	case shortSide > 0:
		return "360p"
	default:
		return strings.TrimSpace(raw)
	}
}

func extractNoteTags(tags []xhsTag) []string {
	if len(tags) == 0 {
		return nil
	}
	var out []string
	seen := make(map[string]bool, len(tags))
	for _, t := range tags {
		name := strings.TrimSpace(strings.TrimPrefix(t.Name.trim(), "#"))
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

func extractNoteMusic(note *xhsNote) contract.Music {
	src := note.Music
	if src == nil {
		src = note.SoundTrack
	}
	if src == nil {
		return contract.Music{}
	}
	return contract.Music{
		Title:  firstNonEmpty(src.Title.trim(), src.Name.trim()),
		Author: firstNonEmpty(src.Author.trim(), src.Artist.trim()),
		URL:    toHTTPS(firstNonEmpty(src.URL.trim(), src.AudioURL.trim())),
		Cover:  toHTTPS(firstNonEmpty(src.Cover.trim(), src.CoverURL.trim())),
	}
}

func buildXHSStats(info *xhsInteractInfo) (contract.Statistics, bool) {
	if info == nil {
		return contract.Statistics{}, false
	}
	var s contract.Statistics
	has := false
	if v := parseXHSCount(info.LikedCount); v != nil {
		s.DiggCount = v
		has = true
	}
	if v := parseXHSCount(info.CollectedCount); v != nil {
		s.CollectCount = v
		has = true
	}
	if v := parseXHSCount(info.CommentCount); v != nil {
		s.CommentCount = v
		has = true
	}
	if v := parseXHSCount(info.ShareCount); v != nil {
		s.ShareCount = v
		has = true
	}
	return s, has
}

func parseXHSCount(v any) *int64 {
	if v == nil {
		return nil
	}
	switch val := v.(type) {
	case json.Number:
		if i, err := val.Int64(); err == nil && i >= 0 {
			return &i
		}
		if f, err := val.Float64(); err == nil && f >= 0 {
			n := int64(f)
			return &n
		}
	case float64:
		if val >= 0 && !math.IsNaN(val) && !math.IsInf(val, 0) {
			n := int64(val)
			return &n
		}
	case int64:
		if val >= 0 {
			return &val
		}
	case int:
		if val >= 0 {
			n := int64(val)
			return &n
		}
	case string:
		s := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(val), "+"))
		s = strings.ReplaceAll(s, ",", "")
		if s == "" {
			return nil
		}
		// Xiaohongshu / RedNote zero-engagement button placeholders map to explicit 0.
		switch strings.ToLower(s) {
		case "赞", "点赞", "收藏", "评论", "抢首评", "分享", "转发", "like", "collect", "comment", "share":
			return contract.Int64(0)
		}
		multiplier := 1.0
		lower := strings.ToLower(s)
		switch {
		case strings.HasSuffix(s, "万") || strings.HasSuffix(lower, "w"):
			multiplier = 10000
			s = strings.TrimRight(strings.TrimSuffix(s, "万"), "wW")
		case strings.HasSuffix(s, "亿"):
			multiplier = 100000000
			s = strings.TrimSuffix(s, "亿")
		case strings.HasSuffix(lower, "k"):
			multiplier = 1000
			s = strings.TrimRight(s, "kK")
		case strings.HasSuffix(lower, "m"):
			multiplier = 1000000
			s = strings.TrimRight(s, "mM")
		}
		if f, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil && f >= 0 && !math.IsNaN(f) && !math.IsInf(f, 0) {
			n := int64(math.Round(f * multiplier))
			return &n
		}
	}
	return nil
}

// toHTTPS upgrades case-insensitive `http://` and protocol-relative `//` URLs to `https://`.
func toHTTPS(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "//") {
		return "https:" + raw
	}
	if len(raw) >= 7 && strings.EqualFold(raw[:7], "http://") {
		return "https://" + raw[7:]
	}
	return raw
}

func buildCopywritingInfo(title, rawDesc string, existingTags []string) *CopywritingInfo {
	title = strings.TrimSpace(strings.ReplaceAll(title, "\r\n", "\n"))
	normRaw := strings.TrimSpace(strings.ReplaceAll(rawDesc, "\r\n", "\n"))
	if title == "" && normRaw == "" {
		return nil
	}

	// Merge topic tags from tagList and inline `#话题[话题]#` markup.
	seenTag := make(map[string]bool, len(existingTags)+4)
	tags := make([]string, 0, len(existingTags)+4)
	for _, t := range existingTags {
		t = strings.TrimSpace(strings.TrimPrefix(t, "#"))
		if t == "" || seenTag[t] {
			continue
		}
		seenTag[t] = true
		tags = append(tags, t)
	}
	for _, m := range reXHSTopicMarkup.FindAllStringSubmatch(normRaw, -1) {
		if len(m) < 2 {
			continue
		}
		t := strings.TrimSpace(m[1])
		if t == "" || seenTag[t] {
			continue
		}
		seenTag[t] = true
		tags = append(tags, t)
	}

	cleanDesc := reXHSTopicMarkup.ReplaceAllString(normRaw, "#$1")
	cleanDesc = reXHSUserMarkup.ReplaceAllString(cleanDesc, "@$1")
	cleanDesc = strings.TrimSpace(cleanDesc)

	plainDesc := stripTrailingHashtagLines(cleanDesc)
	fullText := joinTitleAndBody(title, cleanDesc)
	plainText := joinTitleAndBody(title, plainDesc)

	cw := &CopywritingInfo{
		Title:     title,
		Desc:      cleanDesc,
		PlainDesc: plainDesc,
		FullText:  fullText,
		PlainText: plainText,
		Tags:      tags,
		CharCount: utf8.RuneCountInString(fullText),
	}
	if normRaw != "" && normRaw != cleanDesc {
		cw.RawDesc = normRaw
	}
	return cw
}

func stripTrailingHashtagLines(s string) string {
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	for len(lines) > 0 {
		last := strings.TrimSpace(lines[len(lines)-1])
		if last == "" || reHashtagOnlyLn.MatchString(last) {
			lines = lines[:len(lines)-1]
			continue
		}
		break
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func joinTitleAndBody(title, body string) string {
	switch {
	case title == "":
		return body
	case body == "" || title == body:
		return title
	default:
		return title + "\n\n" + body
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
