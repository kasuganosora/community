package homeserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/kasuganosora/community/activitypub"
	"github.com/kasuganosora/community/db"
	"github.com/kasuganosora/community/defaultavatar"
	"github.com/kasuganosora/community/storage"
	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"
	"gorm.io/gorm"
)

const (
	groupAvatarCanvas = 256
	groupAvatarPad    = 8
	groupAvatarGap    = 6
	// groupAvatarLayoutVersion is mixed into the collage fingerprint so a
	// layout change renders again instead of reusing an older image.
	groupAvatarLayoutVersion = "wechat-grid-v1"
	// pairAvatarLayoutVersion is mixed into the two-person fingerprint. Bump it
	// when the pair selection rule changes so a previously generated avatar is
	// published again on backfill and on the periodic scan.
	pairAvatarLayoutVersion  = "pair-v2"
	roomAvatarFingerprintKey = "org.community.generated_avatar_fingerprint"
	roomAvatarFetchTimeout   = 3 * time.Second
)

var groupAvatarBackground = color.RGBA{R: 0xE6, G: 0xE6, B: 0xE6, A: 0xFF}

// Stable, readable tile colors. The initial is drawn in white on top.
var groupAvatarPalette = []color.RGBA{
	{R: 0x3D, G: 0x7E, B: 0xC9, A: 0xFF},
	{R: 0x2F, G: 0x9E, B: 0x6B, A: 0xFF},
	{R: 0xD4, G: 0x7B, B: 0x2A, A: 0xFF},
	{R: 0xC4, G: 0x4E, B: 0x52, A: 0xFF},
	{R: 0x7A, G: 0x5A, B: 0xC4, A: 0xFF},
	{R: 0x1F, G: 0x8A, B: 0x9E, A: 0xFF},
	{R: 0xB4, G: 0x4A, B: 0x86, A: 0xFF},
	{R: 0x5C, G: 0x6B, B: 0x7A, A: 0xFF},
}

type collageTile struct {
	image   image.Image
	initial string
	userID  string
}

// groupAvatarPlacements returns one square per participant, at most nine,
// in reading order (top to bottom, left to right). Counts below 3 have no
// collage. The tile size follows a 2-column grid for 3 and 4 people and a
// 3-column grid otherwise. Rows that are shorter than the grid are centered,
// and a 5- or 6-person collage centers its two rows vertically.
func groupAvatarPlacements(count int) []image.Rectangle {
	if count < 3 {
		return nil
	}
	if count > 9 {
		count = 9
	}
	cols, rows := groupAvatarRows(count)
	span := groupAvatarCanvas - 2*groupAvatarPad
	tile := (span - (cols-1)*groupAvatarGap) / cols
	if tile < 1 {
		tile = 1
	}
	gridSpan := cols*tile + (cols-1)*groupAvatarGap
	originX := (groupAvatarCanvas - gridSpan) / 2
	contentH := len(rows)*tile + (len(rows)-1)*groupAvatarGap
	originY := (groupAvatarCanvas - contentH) / 2
	out := make([]image.Rectangle, 0, count)
	for r, n := range rows {
		rowW := n*tile + (n-1)*groupAvatarGap
		x0 := originX + (gridSpan-rowW)/2
		y0 := originY + r*(tile+groupAvatarGap)
		for i := 0; i < n; i++ {
			x := x0 + i*(tile+groupAvatarGap)
			out = append(out, image.Rect(x, y0, x+tile, y0+tile))
		}
	}
	return out
}

func groupAvatarRows(count int) (cols int, rows []int) {
	switch count {
	case 3:
		return 2, []int{1, 2}
	case 4:
		return 2, []int{2, 2}
	case 5:
		return 3, []int{2, 3}
	case 6:
		return 3, []int{3, 3}
	case 7:
		return 3, []int{1, 3, 3}
	case 8:
		return 3, []int{2, 3, 3}
	default:
		return 3, []int{3, 3, 3}
	}
}

func renderGroupAvatarCollage(tiles []collageTile) *image.RGBA {
	if len(tiles) > 9 {
		tiles = tiles[:9]
	}
	dst := image.NewRGBA(image.Rect(0, 0, groupAvatarCanvas, groupAvatarCanvas))
	draw.Draw(dst, dst.Bounds(), &image.Uniform{groupAvatarBackground}, image.Point{}, draw.Src)
	for i, rect := range groupAvatarPlacements(len(tiles)) {
		tile := tiles[i]
		if tile.image != nil && tile.image.Bounds().Dx() > 0 && tile.image.Bounds().Dy() > 0 {
			b := tile.image.Bounds()
			side := b.Dx()
			if b.Dy() < side {
				side = b.Dy()
			}
			crop := image.Rect(b.Min.X+(b.Dx()-side)/2, b.Min.Y+(b.Dy()-side)/2, b.Min.X+(b.Dx()-side)/2+side, b.Min.Y+(b.Dy()-side)/2+side)
			xdraw.CatmullRom.Scale(dst, rect, tile.image, crop, xdraw.Src, nil)
			continue
		}
		draw.Draw(dst, rect, &image.Uniform{groupAvatarTileColor(tile.userID)}, image.Point{}, draw.Src)
		drawGroupAvatarInitial(dst, rect, tile.initial)
	}
	return dst
}

func groupAvatarTileColor(userID string) color.RGBA {
	sum := sha256.Sum256([]byte(userID))
	return groupAvatarPalette[int(sum[0])%len(groupAvatarPalette)]
}

// drawGroupAvatarInitial paints a crisp scaled bitmap glyph. The face is the
// standard library's fixed ASCII font, so a missing system font cannot fail
// the collage.
func drawGroupAvatarInitial(dst *image.RGBA, tile image.Rectangle, initial string) {
	letter := '?'
	for _, r := range initial {
		letter = r
		break
	}
	face := basicfont.Face7x13
	dr, mask, maskp, _, ok := face.Glyph(fixed.P(0, face.Ascent), letter)
	if !ok || mask == nil || dr.Empty() {
		return
	}
	scale := tile.Dx() / 28
	if scale < 2 {
		scale = 2
	}
	if scale > 8 {
		scale = 8
	}
	gw, gh := dr.Dx()*scale, dr.Dy()*scale
	ox := tile.Min.X + (tile.Dx()-gw)/2
	oy := tile.Min.Y + (tile.Dy()-gh)/2
	fg := color.RGBA{R: 0xFF, G: 0xFF, B: 0xFF, A: 0xFF}
	for y := 0; y < dr.Dy(); y++ {
		for x := 0; x < dr.Dx(); x++ {
			_, _, _, a := mask.At(maskp.X+x, maskp.Y+y).RGBA()
			if a < 0x8000 {
				continue
			}
			for sy := 0; sy < scale; sy++ {
				for sx := 0; sx < scale; sx++ {
					px, py := ox+x*scale+sx, oy+y*scale+sy
					if image.Pt(px, py).In(tile) {
						dst.SetRGBA(px, py, fg)
					}
				}
			}
		}
	}
}

func roomAvatarFingerprint(layout string, parts []roomAvatarSubject) string {
	h := sha256.New()
	_, _ = h.Write([]byte(layout))
	_, _ = h.Write([]byte{0})
	for _, part := range parts {
		_, _ = h.Write([]byte(part.userID))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(part.initial))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(part.avatarURL))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (hs *HomeServer) loadCollageImage(ctx context.Context, mxc string) (image.Image, error) {
	if !validBridgeMXC(mxc) || isDefaultAvatarMXC(mxc) {
		return nil, errors.New("avatar url is not usable")
	}
	ctx, cancel := context.WithTimeout(ctx, roomAvatarFetchTimeout)
	defer cancel()
	data, err := hs.readAvatarMXC(ctx, mxc)
	if err != nil {
		return nil, err
	}
	decoded, _, err := decodeAvatarImage(data)
	if err != nil {
		return nil, err
	}
	return decoded, nil
}

func (hs *HomeServer) readAvatarMXC(ctx context.Context, mxc string) ([]byte, error) {
	uri, err := url.Parse(mxc)
	if err != nil || uri.Scheme != "mxc" || uri.Host == "" {
		return nil, errors.New("invalid avatar mxc")
	}
	mediaID := strings.TrimPrefix(uri.Path, "/")
	if mediaID == "" || strings.Contains(mediaID, "/") {
		return nil, errors.New("invalid avatar mxc")
	}
	if hs != nil && hs.Config != nil && (uri.Host == hs.Config.ServerName || localAvatarMediaExists(ctx, uri.Host, mediaID)) {
		return readLocalAvatarBytes(ctx, uri.Host, mediaID)
	}
	if hs == nil {
		return nil, errors.New("remote avatar unavailable")
	}
	body, release, err := hs.remoteMedia().Open(ctx, uri.Host, mediaID, "download", nil)
	if err != nil {
		return nil, err
	}
	defer release()
	defer body.Close()
	return readLimitedAvatar(body.Body)
}

func localAvatarMediaExists(ctx context.Context, server, mediaID string) bool {
	var count int64
	err := db.GetDB().WithContext(ctx).Model(&MatrixMedia{}).Where("server_name = ? AND media_id = ? AND gc_state = ?", server, mediaID, "").Count(&count).Error
	return err == nil && count > 0
}

func readLocalAvatarBytes(ctx context.Context, server, mediaID string) ([]byte, error) {
	if strings.HasPrefix(mediaID, defaultavatar.MediaPrefix) {
		return nil, errors.New("default avatar")
	}
	var media MatrixMedia
	err := db.GetDB().WithContext(ctx).Where("server_name = ? AND media_id = ?", server, mediaID).First(&media).Error
	if err != nil {
		return nil, err
	}
	if media.GCState != "" {
		return nil, errors.New("avatar media unavailable")
	}
	var reader io.ReadCloser
	if media.RemoteURL != "" {
		remote, err := openBridgeAttachment(ctx, media.RemoteURL, activitypub.NewAuthenticatedMediaHTTPClient(nil))
		if err != nil {
			return nil, err
		}
		defer remote.Close()
		reader = remote.Body
	} else {
		reader, err = openMatrixFile(media.FilePath)
		if err != nil {
			return nil, err
		}
		defer reader.Close()
	}
	return readLimitedAvatar(reader)
}

func readLimitedAvatar(reader io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, bridgeAvatarMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || len(data) > bridgeAvatarMaxBytes {
		return nil, errors.New("avatar payload is empty or too large")
	}
	return data, nil
}

// storeGeneratedRoomAvatar writes the PNG once per byte contents. A repeated
// render of the same image reuses the existing MXC instead of inserting
// another media row.
func (hs *HomeServer) storeGeneratedRoomAvatar(ctx context.Context, sender string, pngBytes []byte) (string, error) {
	if hs == nil || hs.Config == nil {
		return "", errors.New("homeserver is not configured")
	}
	sum := sha256.Sum256(pngBytes)
	key := "matrix/local/room-avatars/" + hex.EncodeToString(sum[:]) + ".png"
	conn := db.GetDB().WithContext(ctx)
	var existing MatrixMedia
	err := conn.Where("server_name = ? AND file_path = ?", hs.Config.ServerName, key).First(&existing).Error
	if err == nil {
		if existing.GCState != "" {
			return "", errors.New("generated avatar media is unavailable")
		}
		return "mxc://" + hs.Config.ServerName + "/" + existing.MediaID, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return "", err
	}
	if err = storage.Default().Put(ctx, key, bytes.NewReader(pngBytes), int64(len(pngBytes)), "image/png"); err != nil {
		return "", err
	}
	side := groupAvatarCanvas
	media := MatrixMedia{
		Origin:      "local",
		GCEligible:  true,
		MediaID:     generateMediaID(),
		ServerName:  hs.Config.ServerName,
		UploaderID:  sender,
		FilePath:    key,
		FileName:    "room-avatar.png",
		ContentType: "image/png",
		FileSize:    int64(len(pngBytes)),
		Width:       &side,
		Height:      &side,
	}
	if err = conn.Create(&media).Error; err != nil {
		return "", err
	}
	return "mxc://" + hs.Config.ServerName + "/" + media.MediaID, nil
}

func encodeCollagePNG(img image.Image) ([]byte, error) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
