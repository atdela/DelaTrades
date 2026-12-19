package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash/fnv"
	"image"
	"image/color"
	_ "image/png"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	mygostyle "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	xdraw "golang.org/x/image/draw"

	"candle/lang"
	"candle/market"
)

// The coins' icons go beside their names: in the watchlist, the search, the
// top bar and the legend. Binance's website lists them (market.Binance.Icons),
// and the list and the icons are kept in the cache folder, so each is
// fetched once: ~/Library/Caches/Dela.ai on macOS, %LOCALAPPDATA%\Dela.ai on
// Windows. Until a coin's icon is in, or when it has none, or binance.com is
// out of reach (it takes a proxy from mainland China), its first letter on a
// disc stands in.

const (
	iconListAge  = 7 * 24 * time.Hour // the list is asked for again after a week
	iconRetry    = 10 * time.Minute   // what did not come is asked for again after this
	iconParallel = 4                  // downloads at once: a search shows 50 coins
	// iconPixels is the most an icon keeps across: they show at 26 DIPs
	// at most, 52 pixels on a Retina screen, more zoomed in. A bitmap keeps its pixels and
	// halvings for good, and some logos come at 1534×1225 (SanDisk's):
	// 10 MB kept to draw 44 pixels.
	iconPixels = 64
	iconLimit  = 128
)

// icons is where the icons are at. Like the rest of application it belongs
// to the main thread: the list and the icons come in with spawn and post.
type icons struct {
	dir   string // the cache folder, "" to keep nothing
	list  func(context.Context) (map[string]string, error)
	fetch func(ctx context.Context, url string) ([]byte, error)

	urls     map[string]string // the icons' addresses by coin, once the list is in
	listing  bool              // the list is on its way
	asked    bool              // Binance gave the list this run
	listFail time.Time         // when it last did not come
	bitmaps  map[string]*ui.Bitmap
	used     map[string]uint64
	clock    uint64
	busy     map[string]bool      // coming
	failed   map[string]time.Time // did not come, and when
	slots    chan struct{}        // bounds the downloads
}

func newIcons(dir string, list func(context.Context) (map[string]string, error), fetch func(context.Context, string) ([]byte, error)) icons {
	return icons{
		dir: dir, list: list, fetch: fetch,
		bitmaps: map[string]*ui.Bitmap{}, used: map[string]uint64{}, busy: map[string]bool{}, failed: map[string]time.Time{},
		slots: make(chan struct{}, iconParallel),
	}
}

// iconDir is the cache folder for the icons, "" when there is none.
func iconDir() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return appDir(dir)
}

// loadIcons reads the list of icons from the cache folder or, a week old or
// missing, from Binance, keeping the old one if Binance does not answer.
// remote asks Binance whatever the folder holds: for a coin the list kept
// lacks, listed since.
func (a *application) loadIcons(remote bool) {
	ic := &a.icons
	if ic.listing || time.Since(ic.listFail) < iconRetry || ic.urls != nil && !remote {
		return
	}
	ic.listing = true
	dir, list := ic.dir, ic.list
	a.spawn(func() {
		var urls map[string]string
		fresh, asked := false, false
		if !remote {
			urls, fresh = readIconList(dir)
		}
		if !fresh {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			got, err := list(ctx)
			cancel()
			if err == nil {
				urls, asked = got, true
				writeIconList(dir, got)
			}
		}
		a.post(func() {
			ic.listing = false
			ic.asked = ic.asked || asked
			if urls == nil {
				ic.listFail = time.Now()
				return
			}
			ic.urls = urls
		})
	})
}

// icon is coin's icon, nil until it is in or when there is none. Asked for
// the first time, it is read from the cache folder or downloaded.
func (a *application) icon(coin string) *ui.Bitmap {
	ic := &a.icons
	if b := ic.bitmaps[coin]; b != nil {
		ic.clock++
		ic.used[coin] = ic.clock
		return b
	}
	var u string
	decode := decodeIcon
	if code, ok := strings.CutPrefix(coin, "US:"); ok { // a stock's logo: no list to ask
		u, decode = market.StockLogo(code), decodeLogo
	} else {
		if ic.urls == nil {
			a.loadIcons(false)
			return nil
		}
		u = ic.urls[coin]
		if u == "" && !ic.asked { // a coin listed since the list was kept
			a.loadIcons(true)
		}
	}
	if u == "" || ic.busy[coin] || time.Since(ic.failed[coin]) < iconRetry {
		return nil
	}
	ic.busy[coin] = true
	file := iconFile(ic.dir, coin, u)
	fetch, slots := ic.fetch, ic.slots
	a.spawn(func() {
		slots <- struct{}{}
		data, err := os.ReadFile(file)
		var b *ui.Bitmap
		if err == nil {
			b, err = decode(data)
		}
		if err != nil { // not kept yet, or damaged
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			data, err = fetch(ctx, u)
			cancel()
			if err == nil {
				if b, err = decode(data); err == nil {
					writeFile(file, data)
				}
			}
		}
		<-slots
		a.post(func() {
			delete(ic.busy, coin)
			if err != nil {
				ic.failed[coin] = time.Now()
				if errors.Is(err, market.ErrNoIcon) { // none there: not asked again this run
					ic.failed[coin] = time.Now().Add(100 * 365 * 24 * time.Hour)
				}
				return
			}
			delete(ic.failed, coin)
			if len(ic.bitmaps) >= iconLimit {
				var oldest string
				for key := range ic.bitmaps {
					if oldest == "" || ic.used[key] < ic.used[oldest] {
						oldest = key
					}
				}
				delete(ic.used, oldest)
				delete(ic.bitmaps, oldest)
			}
			b.ReleasePixels()
			ic.bitmaps[coin] = b
			ic.clock++
			ic.used[coin] = ic.clock
		})
	})
	return nil
}

// decodeIcon decodes an icon, made iconPixels across at most.
func decodeIcon(data []byte) (*ui.Bitmap, error) {
	// A small PNG can restore its original pixels after a GPU upload.
	if cfg, format, err := image.DecodeConfig(bytes.NewReader(data)); err == nil && format == "png" && cfg.Width <= iconPixels && cfg.Height <= iconPixels && len(data) < 4*cfg.Width*cfg.Height {
		return ui.DecodeBitmap(data)
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if sz := img.Bounds().Size(); sz.X <= iconPixels && sz.Y <= iconPixels {
		return ui.NewBitmap(img), nil
	}
	return ui.NewBitmap(shrink(img, iconPixels, nil)), nil
}

// CatmullRom.NewScaler reuses the filter weights and row scratch for icons
// from the same feed, which usually have the same source dimensions.
type iconScaler struct {
	size   [4]int
	scaler xdraw.Scaler
}

var iconKernel atomic.Pointer[iconScaler]

// shrink is img made n across at most, its shape kept.
func shrink(img image.Image, n int, buf []byte) *image.RGBA {
	sz := img.Bounds().Size()
	w, h := sz.X, sz.Y
	switch {
	case w <= n && h <= n:
	case w > h:
		w, h = n, max(1, h*n/w)
	default:
		w, h = max(1, w*n/h), n
	}
	var small *image.RGBA
	if len(buf) >= 4*w*h {
		small = &image.RGBA{Pix: buf[:4*w*h], Stride: 4 * w, Rect: image.Rect(0, 0, w, h)}
	} else {
		small = image.NewRGBA(image.Rect(0, 0, w, h))
	}
	var scaler xdraw.Scaler = xdraw.CatmullRom
	if sz.X <= logoSide && sz.Y <= logoSide {
		size := [4]int{w, h, sz.X, sz.Y}
		k := iconKernel.Load()
		if k == nil || k.size != size {
			k = &iconScaler{size, xdraw.CatmullRom.NewScaler(w, h, sz.X, sz.Y)}
			iconKernel.Store(k)
		}
		scaler = k.scaler
	}
	scaler.Scale(small, small.Bounds(), img, img.Bounds(), xdraw.Src, nil)
	return small
}

// decodeLogo decodes a company's logo as the disc it shows on.
func decodeLogo(data []byte) (*ui.Bitmap, error) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	return ui.NewBitmap(logoDisc(img)), nil
}

// The discs a logo goes on that has no tile of its own: white, or dark for
// one drawn in white for a dark page (Invesco's QQQ).
var (
	logoWhite = color.RGBA{0xff, 0xff, 0xff, 0xff}
	logoDark  = color.RGBA{0x1e, 0x22, 0x2d, 0xff}
)

// logoDisc is a company's logo made a disc iconPixels across. FMP's logos
// are a mark on nothing (Tesla's) or on a square tile of a color (Equinix's
// white, iShares' blue), its corners rounded at times (PDD's): put as it is
// in a disc, the tile shows as a square in it. The disc is the tile's color,
// else white, or dark for a mark mostly light; the mark, the room around it
// cut off, fills it, its diagonal logoInk of the disc's width.
func logoDisc(img image.Image) *image.RGBA {
	scratch := logoScratch.Get().(*[4 * logoSide * logoSide]byte)
	defer logoScratch.Put(scratch)
	src := shrink(img, logoSide, scratch[:])
	bg, tiled := logoTile(src)
	if tiled { // what of a rounded tile's corners shows past the disc
		clipToDisc(src, bg)
	}
	mark, light := logoMark(src, bg, tiled)
	fill := bg
	switch {
	case tiled:
	case light:
		fill = logoDark
	default:
		fill = logoWhite
	}
	n := iconPixels
	out := image.NewRGBA(image.Rect(0, 0, n, n))
	xdraw.Draw(out, out.Bounds(), &image.Uniform{fill}, image.Point{}, xdraw.Src)
	w, h := float64(mark.Dx()), float64(mark.Dy())
	s := logoInk * float64(n) / math.Hypot(w, h)
	dw, dh := max(1, int(math.Round(w*s))), max(1, int(math.Round(h*s)))
	at := image.Rect((n-dw)/2, (n-dh)/2, (n-dw)/2+dw, (n-dh)/2+dh)
	xdraw.CatmullRom.Scale(out, at, src, mark, xdraw.Over, nil)
	clipToDisc(out, color.RGBA{})
	return out
}

// logoInk is how much of a logo's disc the mark spans corner to corner.
const logoInk = 0.84
const logoSide = 4 * iconPixels

var logoScratch = sync.Pool{New: func() any { return new([4 * logoSide * logoSide]byte) }}

// logoTile is the color of the tile a logo is drawn on: what the middles of
// its four sides agree on, opaque. A mark on nothing has none.
func logoTile(img *image.RGBA) (color.RGBA, bool) {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	in := max(2, min(w, h)*6/100)
	c := img.RGBAAt(b.Min.X+w/2, b.Min.Y+in)
	if c.A < 0xf0 {
		return color.RGBA{}, false
	}
	for _, p := range []image.Point{{w / 2, h - 1 - in}, {in, h / 2}, {w - 1 - in, h / 2}} {
		if !sameInk(img.RGBAAt(b.Min.X+p.X, b.Min.Y+p.Y), c) {
			return color.RGBA{}, false
		}
	}
	return c, true
}

// sameInk is whether two opaque colors look the same: a tile's faint gradient
// (SpaceX's) is one color.
func sameInk(p, q color.RGBA) bool {
	d := func(a, b uint8) int { return max(int(a)-int(b), int(b)-int(a)) }
	return p.A >= 0xf0 && q.A >= 0xf0 && d(p.R, q.R)+d(p.G, q.G)+d(p.B, q.B) < 48
}

// logoMark is where a logo's mark is, apart from its tile or the nothing
// around it, and whether it is mostly light.
func logoMark(img *image.RGBA, bg color.RGBA, tiled bool) (image.Rectangle, bool) {
	var mark image.Rectangle
	var ink, light int
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			c := img.RGBAAt(x, y)
			if c.A < 0x20 || tiled && sameInk(c, bg) {
				continue
			}
			mark = mark.Union(image.Rect(x, y, x+1, y+1))
			ink += int(c.A)
			// premultiplied: light against its own alpha
			if 299*int(c.R)+587*int(c.G)+114*int(c.B) > 820*int(c.A) {
				light += int(c.A)
			}
		}
	}
	if mark.Empty() {
		return b, false
	}
	return mark, light*4 > ink*3
}

// clipToDisc paints what of img lies past the disc inscribed in it with
// out, its edge smoothed.
func clipToDisc(img *image.RGBA, out color.RGBA) {
	b := img.Bounds()
	cx, cy := float64(b.Min.X+b.Max.X)/2, float64(b.Min.Y+b.Max.Y)/2
	r := float64(min(b.Dx(), b.Dy())) / 2
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			in := math.Max(0, math.Min(1, r-math.Hypot(float64(x)+0.5-cx, float64(y)+0.5-cy)+0.5))
			if in == 1 {
				continue
			}
			c := img.RGBAAt(x, y)
			mix := func(a, b uint8) uint8 { return uint8(math.Round(float64(a)*in + float64(b)*(1-in))) }
			img.SetRGBA(x, y, color.RGBA{mix(c.R, out.R), mix(c.G, out.G), mix(c.B, out.B), mix(c.A, out.A)})
		}
	}
}

// symIcon is sym's icon, size across: a coin's picture, a stock's logo, the
// same for a perpetual on either, or for a future, and until a picture is
// in, the first letter of its code.
func (a *application) symIcon(sym string, size float32) ui.Element {
	base, _ := a.names(sym)
	if logo := a.logoOf(sym); logo != "" {
		return a.marketIcon(logo, base, size, true)
	}
	if b, ok := a.badgeOf(sym); ok {
		return badgeDisc(lang.T(b.text), mygostyle.Hex(b.color), size)
	}
	if market.IsListed(sym) {
		return letterDisc(base, size)
	}
	coin := iconCoin(base)
	return a.marketIcon(coin, coin, size, false)
}

// logoOf is the stock whose logo sym wears, "US:NVDA": its own, or a
// perpetual's on it; "" for none.
func (a *application) logoOf(sym string) string {
	if strings.HasPrefix(sym, "US:") {
		return sym
	}
	if !market.IsPerp(sym) || a.infos[sym].Desc != "股票永续" {
		return ""
	}
	base, _ := a.names(sym)
	if code, ok := perpStocks[base]; ok {
		return code
	}
	return "US:" + base
}

// perpStocks are the stock perpetuals whose code is not the US stock's:
// SK hynix's Korean shares by its US one, Berkshire's B shares with Yahoo's
// dash. One on no US stock (TENCENT) finds no logo and keeps its letter.
var perpStocks = map[string]string{"SKHYNIX": "US:SKHY", "BRKB": "US:BRK-B"}

// badgeOf is sym's badge: a future's or an index's, or the metal a
// perpetual trades, as the future on it.
func (a *application) badgeOf(sym string) (badge, bool) {
	if b, ok := badges[sym]; ok {
		return b, true
	}
	if !market.IsPerp(sym) || a.infos[sym].Desc != "商品永续" {
		return badge{}, false
	}
	base, _ := a.names(sym)
	b, ok := perpBadges[base]
	return b, ok
}

type badge struct{ text, color string }

// badges are the marks of the futures and indices, as TradingView has them:
// the index a contract follows, or its metal, on a color of its own, where
// a letter would make NQ and MNQ, or ES and the S&P, look alike.
var badges = map[string]badge{
	"CME:ES": {"500", "#e03131"}, "CME:MES": {"500", "#e03131"},
	"CME:NQ": {"100", "#2962ff"}, "CME:MNQ": {"100", "#2962ff"},
	"CME:YM": {"30", "#1e3a8a"}, "CME:MYM": {"30", "#1e3a8a"},
	"CME:RTY": {"2K", "#7c3aed"}, "CME:M2K": {"2K", "#7c3aed"},
	"CME:GC": {"Au", "#c99a06"}, "CME:MGC": {"Au", "#c99a06"},
	"CME:SI": {"Ag", "#64748b"},
	"CME:CL": {"OIL", "#374151"}, "CME:MCL": {"OIL", "#374151"},
	"SSE:000001": {"上证", "#1d4ed8"}, "HKEX:HSI": {"恒指", "#d92d20"}, "CBOE:VIX": {"VIX", "#d97706"},
}

// perpBadges are Binance's commodity perpetuals' by what they trade: the
// metals and the oils as their futures. COPPER has its letter.
var perpBadges = map[string]badge{
	"XAU": badges["CME:GC"], "XAG": badges["CME:SI"],
	"XPT": {"Pt", "#475569"}, "XPD": {"Pd", "#78716c"},
	"CL": badges["CME:CL"], "BZ": badges["CME:CL"], "NATGAS": {"GAS", "#0e7490"},
}

// badgeDisc is text on a disc of bg, smaller the longer it is.
func badgeDisc(text string, bg mygostyle.Color, size float32) ui.Element {
	fs := size * 0.5
	switch n := len([]rune(text)); {
	case n >= 3:
		fs = size * 0.34
	case n == 2:
		fs = size * 0.4
	}
	return ui.Box().Style(mygostyle.Width(size), mygostyle.Height(size), mygostyle.Radius(size/2), mygostyle.NoShrink(true), mygostyle.Align(mygostyle.Center), mygostyle.Justify(mygostyle.Center), mygostyle.Background(bg)).Children(func() {
		ui.Text(text).Style(mygostyle.FontSize(float32(math.Round(float64(fs)*2)/2)), mygostyle.FontWeight(700), mygostyle.TextColor(onColor(bg)), mygostyle.SingleLine(true)).PassThrough(true)
	})
}

// iconCoin is the coin whose icon a market's goes by: a perpetual counted in
// thousands, 1000PEPE, has PEPE's.
func iconCoin(base string) string {
	for _, p := range []string{"1000000", "10000", "1000", "1M"} {
		if c, ok := strings.CutPrefix(base, p); ok && c != "" && c[0] >= 'A' && c[0] <= 'Z' {
			return c
		}
	}
	return base
}

// coinIcon is coin's icon, size across, as a disc: the picture, or its first
// letter until there is one.
func (a *application) marketIcon(key, fallback string, size float32, ring bool) ui.Element {
	box := ui.Box().Style(mygostyle.Width(size), mygostyle.Height(size), mygostyle.NoShrink(true))
	c := ui.Current()
	shown := a.icon(key)
	// A mounted row owns its displayed icon even after the cache evicts it.
	bitmap := modelValue(a, func() *ui.Bitmap {
		if b := a.icons.bitmaps[key]; b != nil {
			shown = b
		}
		return shown
	})
	urls := modelValue(a, func() bool { return a.icons.urls[key] != "" })
	ui.Watch(urls.Get, func(available, _ bool) {
		if available && a.icons.bitmaps[key] == nil {
			a.icon(key)
		}
	})
	return box.Children(func() {
		ui.DynamicOn(bitmap.Get, func(b *ui.Bitmap) {
			if b == nil {
				letterDisc(fallback, size)
				return
			}
			pic := ui.Image(b).Style(mygostyle.Width(size), mygostyle.Height(size), mygostyle.Radius(size/2))
			if ring {
				pic.Style(mygostyle.BorderWidth(1), mygostyle.BorderColor(func() mygostyle.Color {
					if c.Theme().Dark {
						return mygostyle.RGBA(255, 255, 255, .16)
					}
					return mygostyle.RGBA(0, 0, 0, .08)
				}))
			}
		})
	})
}

// letterDisc is name's first letter on a disc of its color.
func letterDisc(coin string, size float32) ui.Element {
	bg := discColor(coin)
	return ui.Box().Style(mygostyle.Width(size), mygostyle.Height(size), mygostyle.Radius(size/2), mygostyle.NoShrink(true), mygostyle.Align(mygostyle.Center), mygostyle.Justify(mygostyle.Center), mygostyle.Background(bg)).Children(func() {
		// The letter lets the pointer through to the disc: in the legend the
		// disc lets it through to the chart.
		ui.Text(initial(coin)).Style(mygostyle.FontSize(float32(int(size*0.5))), mygostyle.FontWeight(600), mygostyle.TextColor(onColor(bg)), mygostyle.SingleLine(true)).PassThrough(true)
	})
}

// discColors are the stand-ins' colors, one for each coin by its name.
var discColors = []mygostyle.Color{
	mygostyle.Hex("#f7931a"), mygostyle.Hex("#627eea"), mygostyle.Hex("#26a17b"), mygostyle.Hex("#e84142"), mygostyle.Hex("#8247e5"),
	mygostyle.Hex("#2775ca"), mygostyle.Hex("#f0b90b"), mygostyle.Hex("#14b8a6"), mygostyle.Hex("#ec4899"), mygostyle.Hex("#64748b"),
}

func discColor(coin string) mygostyle.Color {
	h := fnv.New32a()
	h.Write([]byte(coin))
	return discColors[h.Sum32()%uint32(len(discColors))]
}

// initial is the first letter of coin, as 1000SATS's S; its first character
// when it has no letter.
func initial(coin string) string {
	for _, r := range coin {
		if unicode.IsLetter(r) {
			return string(unicode.ToUpper(r))
		}
	}
	for _, r := range coin {
		return string(r)
	}
	return "?"
}

// iconFile is where coin's icon from u is kept: its name carries the
// address, so an icon Binance changes is fetched again.
func iconFile(dir, coin, u string) string {
	if dir == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(u))
	name := coin
	for _, r := range coin {
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9') {
			name = "x" + hex.EncodeToString([]byte(coin)) // nothing a file name could choke on
			break
		}
	}
	return filepath.Join(dir, "icons", name+"-"+hex.EncodeToString(sum[:4]))
}

func iconListFile(dir string) string { return filepath.Join(dir, "icons.json") }

// readIconList is the list kept in dir, if any, and whether it is under a
// week old.
func readIconList(dir string) (map[string]string, bool) {
	if dir == "" {
		return nil, false
	}
	f := iconListFile(dir)
	data, err := os.ReadFile(f)
	if err != nil {
		return nil, false
	}
	var urls map[string]string
	if json.Unmarshal(data, &urls) != nil || len(urls) == 0 {
		return nil, false
	}
	fi, err := os.Stat(f)
	return urls, err == nil && time.Since(fi.ModTime()) < iconListAge
}

func writeIconList(dir string, urls map[string]string) {
	if dir == "" {
		return
	}
	if data, err := json.Marshal(urls); err == nil {
		writeFile(iconListFile(dir), data)
	}
}

// writeFile writes beside name and renames over it, so a reader never sees
// half of it. An empty name keeps nothing.
func writeFile(name string, data []byte) {
	if name == "" || os.MkdirAll(filepath.Dir(name), 0o755) != nil {
		return
	}
	tmp := name + ".tmp"
	if os.WriteFile(tmp, data, 0o644) != nil {
		os.Remove(tmp)
		return
	}
	if os.Rename(tmp, name) != nil {
		os.Remove(tmp)
	}
}
