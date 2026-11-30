package main

import (
	"github.com/gopherjs/gopherjs/js"
)

// palette is a complete colour scheme. Switching palettes must swap all three
// colours (both rain layers and the page background) together so a frame never
// mixes an old and a new scheme.
type palette struct {
	lowColor   string
	highColor  string
	background string
}

var palettes = []palette{
	{lowColor: "#6ba5b8", highColor: "#5b95a8", background: "#dcedfe"},
	{lowColor: "#3b806d", highColor: "#5b9b9b", background: "#000000"},
}

const (
	// initialPaletteIndex is the palette the page starts on. The first click
	// advances to the next palette.
	initialPaletteIndex = 1

	overlap             = 0                      // 0-N, allowable drop overlaps for a column
	githubLinkColor     = "rgba(107,165,184,.5)" //"rgba(59,128,109,.5)"
	githubLinkOverColor = "rgba(107,165,184,1)"  //"rgba(59,128,109,1)"
	githubLink          = "http://github.com/tidwall/digitalrain"
	level1Cols          = 40
	level2Cols          = 60
)

func main() {
	sheet := js.Global.Get("document").Call("createElement", "style")
	sheet.Set("innerHTML",
		`html, body {
			padding:0; margin:0; border:0; width:100%; height:100%; overflow:hidden;
		}
		html{
			background: black;
		}`)
	js.Global.Get("document").Get("head").Call("appendChild", sheet)
	js.Global.Get("document").Set("title", "whoa")
	js.Global.Call("addEventListener", "load", func() {
		newApp()
	})
}

type Duration float64

const Second Duration = 1

func itoa(i int) string {
	return js.Global.Get("String").New(i).String()
}
func ftoa(f float64) string {
	return js.Global.Get("String").New(f).String()
}
func randi() int {
	return int(js.Global.Get("Math").Call("random").Float() * 2147483647.0)
}

// frameSize is the single size snapshot shared by the whole scene. It is taken
// once per layout pass, in device pixels (the same units as canvas.width and
// canvas.height). Every rain layer derives its cell size, row count and font
// size from this one value, so the two layers can never be laid out at
// different moments.
type frameSize struct {
	width  float64
	height float64
	ratio  float64
}

// app owns the document, the two rain layers, the shared size snapshot, the
// currently selected palette, and the single animation loop. Nothing draws
// outside a frame produced by this type, which is what keeps the two rain
// layers and the background in lock-step.
type app struct {
	parent *js.Object
	cover  *js.Object
	rains  []*DigitalRain

	size          frameSize
	hasSize       bool
	layoutPending bool

	paletteIndex   int
	appliedPalette int
	paletteReady   bool

	lowGlyphCanvas  *GlyphCanvas
	highGlyphCanvas *GlyphCanvas
	linkover        bool

	timestamp    Duration
	hasTimestamp bool
	raf          string
}

func newApp() *app {
	a := &app{
		parent:       js.Global.Get("document").Get("body"),
		paletteIndex: initialPaletteIndex,
	}
	// One glyph sheet per rain layer. A palette switch repaints these in place
	// (and drops their cached glyphs), so the number of canvases never grows.
	a.lowGlyphCanvas = NewGlyphCanvas(palettes[initialPaletteIndex].lowColor)
	a.highGlyphCanvas = NewGlyphCanvas(palettes[initialPaletteIndex].highColor)

	// The two rain layers are built in the same DOM order as before: the dense
	// layer sits at the bottom, the overlay is layered over it, and the bright
	// layer is drawn on top of the overlay.
	rain1 := NewDigitalRain(a, level2Cols, 2, 8, 0.25)
	a.rains = append(a.rains, rain1)

	a.cover = js.Global.Get("document").Call("createElement", "div")
	a.cover.Get("style").Set("height", "100%")
	a.cover.Get("style").Set("width", "100%")
	a.cover.Get("style").Set("background-image", "radial-gradient(ellipse farthest-corner at 45px 45px , #00FFFF 0%, rgba(0, 0, 255, 0) 50%, #0000FF 95%)")
	a.cover.Get("style").Set("opacity", "0.18")
	a.cover.Get("style").Set("position", "absolute")
	// The overlay must never swallow the click that toggles the palette.
	a.cover.Get("style").Set("pointer-events", "none")
	a.parent.Call("appendChild", a.cover)

	rain2 := NewDigitalRain(a, level1Cols, 2, 12, 1.0)
	a.rains = append(a.rains, rain2)

	a.applyLayout()
	a.applyPalette()

	js.Global.Call("addEventListener", "resize", func() {
		// Only flag the resize here. The measurement and both canvas updates
		// happen together at the start of the next frame, so a resize can never
		// leave one layer on a new size and the other on an old one.
		a.layoutPending = true
	})

	a.start()
	return a
}

func (a *app) start() {
	var raf string
	for _, s := range []string{"requestAnimationFrame", "webkitRequestAnimationFrame", "mozRequestAnimationFrame"} {
		if js.Global.Get(s) != js.Undefined {
			raf = s
			break
		}
	}
	if raf == "" {
		panic("requestAnimationFrame is not available")
	}
	a.raf = raf
	var f func(*js.Object)
	f = func(timestampJS *js.Object) {
		js.Global.Call(a.raf, f)
		var seconds float64
		if timestampJS != js.Undefined && timestampJS != nil {
			seconds = timestampJS.Float() / 1000
		}
		a.loop(Duration(seconds))
	}
	js.Global.Call(a.raf, f)
}

// measure takes a fresh size snapshot. Both the body and the window are
// consulted so that environments where the body has not been laid out yet still
// produce a usable size.
func (a *app) measure() frameSize {
	ratio := 1.0
	if v := js.Global.Get("devicePixelRatio"); v != js.Undefined && v != nil {
		if f := v.Float(); f > 0 {
			ratio = f
		}
	}
	width := a.parent.Get("offsetWidth").Float()
	height := a.parent.Get("offsetHeight").Float()
	if width <= 0 {
		width = js.Global.Get("innerWidth").Float()
	}
	if height <= 0 {
		height = js.Global.Get("innerHeight").Float()
	}
	if width < 0 {
		width = 0
	}
	if height < 0 {
		height = 0
	}
	return frameSize{width: width * ratio, height: height * ratio, ratio: ratio}
}

// applyLayout measures once and hands the exact same snapshot to every layer.
// Drops are deliberately left untouched: their column index and row progress
// are size independent, so falling rain survives a resize.
func (a *app) applyLayout() {
	size := a.measure()
	a.layoutPending = false
	if a.hasSize && a.size == size {
		return
	}
	a.size = size
	a.hasSize = true
	for _, r := range a.rains {
		r.applySize(size)
	}
}

func (a *app) applyPalette() {
	p := palettes[a.paletteIndex%len(palettes)]
	a.lowGlyphCanvas.SetColor(p.lowColor)
	a.highGlyphCanvas.SetColor(p.highColor)
	a.parent.Get("style").Set("background", p.background)
	a.appliedPalette = a.paletteIndex
	a.paletteReady = true
}

func (a *app) applyPaletteIfNeeded() {
	if a.paletteReady && a.appliedPalette == a.paletteIndex {
		return
	}
	a.applyPalette()
}

func (a *app) loop(timestamp Duration) {
	if !a.hasTimestamp {
		a.timestamp = timestamp
		a.hasTimestamp = true
		a.present(0, false)
		return
	}
	delta := timestamp - a.timestamp
	a.timestamp = timestamp
	a.present(float64(delta)/float64(Second), true)
}

// present is the only place that paints. Layout, palette and both rain layers
// are all resolved from the current state before a single pixel is drawn, so a
// frame is always entirely old or entirely new.
func (a *app) present(delta float64, advance bool) {
	if a.layoutPending || !a.hasSize {
		a.applyLayout()
	}
	a.applyPaletteIfNeeded()
	if advance {
		for _, r := range a.rains {
			r.update(delta, a.timestamp)
		}
	}
	for _, r := range a.rains {
		r.draw(a.timestamp)
	}
}

func (a *app) overLink(x float64, y float64) bool {
	if !a.hasSize || a.size.ratio <= 0 {
		return false
	}
	cssWidth := a.size.width / a.size.ratio
	cssHeight := a.size.height / a.size.ratio
	return x > cssWidth-320 && y > cssHeight-50
}

func (a *app) click(x float64, y float64) {
	// Finish any pending resize before deciding or painting, so a click that
	// races with a resize still uses the newest size snapshot.
	if a.layoutPending || !a.hasSize {
		a.applyLayout()
	}
	if a.overLink(x, y) {
		js.Global.Set("location", githubLink)
		return
	}
	a.paletteIndex++
	a.applyPalette()
	// Repaint immediately with the size snapshot that was just resolved. The
	// next animation frame will repaint again from the same state; because the
	// palette is stored as the target index (not a queued toggle), rapid clicks
	// can only ever converge on the last one.
	a.present(0, false)
}

func (a *app) move(x float64, y float64) {
	over := a.overLink(x, y)
	a.linkover = over
	cursor := "default"
	if over {
		cursor = "pointer"
	}
	for _, r := range a.rains {
		r.canvas.Get("style").Set("cursor", cursor)
	}
}

// eventCoord reads a coordinate from a mouse event, preferring offset
// coordinates (CSS pixels relative to the canvas) and falling back to x/y and
// client coordinates for synthetic events.
func eventCoord(ev *js.Object, names ...string) float64 {
	for _, name := range names {
		v := ev.Get(name)
		if v == js.Undefined || v == nil {
			continue
		}
		if js.Global.Get("Number").Call("isFinite", v).Bool() {
			return v.Float()
		}
	}
	return 0
}

type DigitalRain struct {
	app        *app
	canvas     *js.Object
	ctx        *js.Object
	width      float64
	height     float64
	ratio      float64
	cellSize   float64
	maxRows    int
	screenCols int
	minSpeed   int
	maxSpeed   int
	brightness float64
	drops      []*waterDrop
}

func NewDigitalRain(a *app, screenCols int, minSpeed int, maxSpeed int, brightness float64) *DigitalRain {
	rain := &DigitalRain{
		app:        a,
		screenCols: screenCols,
		minSpeed:   minSpeed,
		maxSpeed:   maxSpeed,
		brightness: brightness,
		ratio:      1,
	}
	rain.canvas = js.Global.Get("document").Call("createElement", "canvas")
	rain.ctx = rain.canvas.Call("getContext", "2d")
	rain.canvas.Get("style").Set("position", "absolute")
	a.parent.Call("appendChild", rain.canvas)

	rain.canvas.Call("addEventListener", "click", func(ev *js.Object) {
		x := eventCoord(ev, "offsetX", "x", "clientX")
		y := eventCoord(ev, "offsetY", "y", "clientY")
		a.click(x, y)
	})
	rain.canvas.Call("addEventListener", "mousemove", func(ev *js.Object) {
		x := eventCoord(ev, "offsetX", "x", "clientX")
		y := eventCoord(ev, "offsetY", "y", "clientY")
		a.move(x, y)
	})
	return rain
}

// applySize installs a size snapshot on this layer. It never touches the drops.
func (r *DigitalRain) applySize(size frameSize) {
	r.width = size.width
	r.height = size.height
	r.ratio = size.ratio
	if r.ratio <= 0 {
		r.ratio = 1
	}
	w := int(size.width)
	h := int(size.height)
	if w < 0 {
		w = 0
	}
	if h < 0 {
		h = 0
	}
	r.canvas.Set("width", w)
	r.canvas.Set("height", h)
	r.canvas.Get("style").Set("width", ftoa(size.width/r.ratio)+"px")
	r.canvas.Get("style").Set("height", ftoa(size.height/r.ratio)+"px")
	if r.screenCols > 0 {
		r.cellSize = size.width / float64(r.screenCols)
	} else {
		r.cellSize = 0
	}
	r.maxRows = r.computeMaxRows()
}

func (r *DigitalRain) computeMaxRows() int {
	if r.cellSize <= 0 {
		return 0
	}
	return int((r.height / r.cellSize) + 2)
}

type waterDrop struct {
	col     int     // the column the drop it dropping
	row     float64 // the row of the bottom most cell
	start   float64 // the starting row
	speed   float64 // how many cells per second
	glyphs  []int   // random glyph table
	spedup  bool
	created Duration
}

func (r *DigitalRain) dropWaterAtCol(col int, speed float64, length int, start float64, created Duration) {
	wd := &waterDrop{
		col:     col,
		speed:   speed,
		row:     start,
		start:   start,
		created: created,
	}
	wd.glyphs = make([]int, length)
	for i := 0; i < length; i++ {
		wd.glyphs[i] = randi() % glyphsCount
	}
	r.drops = append(r.drops, wd)
}

func (r *DigitalRain) dropRandomWaterDrop(timestamp Duration) {
	if r.screenCols <= 0 || r.maxRows <= 0 {
		return
	}
	col := randi() % r.screenCols
	colcnt := 0
	for _, drop := range r.drops {
		if drop.col == col && int(drop.row)-len(drop.glyphs) < 0 {
			colcnt++
			if colcnt > overlap {
				return // no space
			}
		}
	}
	speed := float64(randi()%(r.maxSpeed-r.minSpeed) + r.minSpeed)
	length := randi()%30 + 10
	start := float64((randi() % r.maxRows) - r.maxRows/2)
	r.dropWaterAtCol(col, speed, length, start, timestamp)
}

// update advances the simulation. It is skipped on redraw-only frames (such as
// the immediate repaint after a palette click) so the rain does not move twice.
// Existing drops are carried over untouched; a resize changes cellSize and
// maxRows only, and both are expressed in size-independent row units, so a
// drop's column and row progress remain valid across any resize sequence. Only
// drops that have genuinely fallen past the new row count are recycled.
func (r *DigitalRain) update(delta float64, timestamp Duration) {
	if delta <= 0 || r.cellSize <= 0 {
		return
	}
	r.dropRandomWaterDrop(timestamp)

	var drops []*waterDrop
	for _, drop := range r.drops {
		ri := randi()
		if !drop.spedup {
			if ri%250 == 0 {
				drop.speed *= float64(ri%3) + 0.8
				drop.spedup = true
			}
		}

		drop.row += delta * drop.speed
		gl := len(drop.glyphs)

		// Recycle only drops that have genuinely left the (possibly new) row
		// range. Everything else keeps its column and row progress.
		if int(drop.row)-gl > r.maxRows {
			continue
		}
		drops = append(drops, drop)

		// Randomly re-roll some visible glyphs so the rain shimmers.
		gcount := int(drop.row - drop.start)
		if gcount > len(drop.glyphs) {
			gcount = len(drop.glyphs)
		}
		for i := 0; i < gcount; i++ {
			if randi()%50 == 0 {
				drop.glyphs[i] = randi() % glyphsCount
			}
		}
	}
	r.drops = drops
}

// draw paints one layer from the installed size snapshot. It is pure: it never
// advances the simulation.
func (r *DigitalRain) draw(timestamp Duration) {
	if r.ctx == nil {
		return
	}
	r.ctx.Call("clearRect", 0, 0, r.width, r.height)
	if r.cellSize <= 0 {
		return
	}

	for _, drop := range r.drops {
		gbrightness := r.brightness
		age := timestamp - drop.created
		if age < Second {
			gbrightness = float64(age / Second)
		}
		if gbrightness <= 0.05 {
			continue
		}

		gcount := int(drop.row - drop.start)
		if gcount > len(drop.glyphs) {
			gcount = len(drop.glyphs)
		}
		for i := 0; i < gcount; i++ {
			brightness := 1 - (float64(i) / float64(gcount))
			row := drop.row - float64(i)
			r.drawGlyphAt(drop.glyphs[i], drop.col, row, brightness*gbrightness, i == 0)
		}
	}
	r.drawTitles()
}

func (r *DigitalRain) drawGlyphAt(nidx int, col int, row float64, brightness float64, head bool) {
	if col < 0 || col > r.screenCols || row < -1 || row > float64(r.maxRows) {
		return
	}
	r.drawGlyphElAt(r.app.lowGlyphCanvas, nidx, col, row, brightness)
	if head {
		r.drawGlyphElAt(r.app.highGlyphCanvas, nidx, col, row, brightness)
	}
}

func (r *DigitalRain) drawGlyphElAt(glyphCanvas *GlyphCanvas, nidx int, col int, row float64, brightness float64) {
	if brightness <= 0.05 {
		return
	}
	if brightness > 1 {
		brightness = 1
	}
	cellSize := r.cellSize
	gy := int(nidx/glyphsCols) * glyphCellSize
	gx := int(nidx%glyphsCols) * glyphCellSize
	cx := cellSize*float64(col) + cellSize/2 - (cellSize*1.5)/2
	cy := cellSize * float64(row)
	glyph := glyphCanvas.Glyph(gx, gy)
	if glyph != nil {
		r.ctx.Call("save")
		r.ctx.Set("globalAlpha", brightness)
		r.ctx.Call("drawImage", glyph, cx, cy, cellSize*1.5, cellSize*1.5)
		r.ctx.Call("restore")
	}
}

func shortLink(link string) string {
	for i := 0; i < len(link); i++ {
		if link[i] == ':' && i+2 < len(link) && link[i+1] == '/' && link[i+2] == '/' {

			return link[i+3:]
		}
	}
	return link
}

func (r *DigitalRain) drawTitle(text string, color string, fontSize float64, y float64) float64 {
	ny := y + (fontSize * 1.5)
	pad := 15 * r.ratio
	x := r.width - pad
	y = r.height - pad - y
	r.ctx.Call("save")
	r.ctx.Set("font", itoa(int(fontSize))+"px Menlo, Consolas, Monospace, Helvetica, Arial, Sans-Serif")
	r.ctx.Set("textAlign", "right")
	r.ctx.Set("lineWidth", 0)
	r.ctx.Set("shadowColor", color)
	r.ctx.Set("shadowBlur", float64(fontSize))
	r.ctx.Set("fillStyle", color)
	r.ctx.Call("fillText", text, x, y)
	r.ctx.Call("restore")
	return ny
}

func (r *DigitalRain) drawTitles() {
	y := float64(0)
	if r.app.linkover {
		r.drawTitle(shortLink(githubLink), githubLinkOverColor, 15*r.ratio, y)
	} else {
		r.drawTitle(shortLink(githubLink), githubLinkColor, 15*r.ratio, y)
	}
}

const (
	glyphs        = "02345789ABCEGIJMNPRVXYZ:>+*~｡､イエカクコシセタツトニハフホミメヤラハヒルرعلحودסצשאיดฟวㅏㅓㅗㅜ-ㅣŁ"
	glyphsCols    = 18
	glyphsCount   = 72
	glyphCellSize = 100
	glyphFontSize = 86
)

type GlyphCanvas struct {
	jso    *js.Object
	color  string
	glyphs map[int]map[int]*js.Object
}

func NewGlyphCanvas(color string) *GlyphCanvas {
	glyphCanvas := &GlyphCanvas{
		jso:   js.Global.Get("document").Call("createElement", "canvas"),
		color: color,
	}
	glyphCanvas.jso.Set("width", glyphCellSize*glyphsCols+glyphCellSize)
	glyphCanvas.jso.Set("height", glyphCellSize*glyphsCount/glyphsCols+glyphCellSize)
	glyphCanvas.render()
	return glyphCanvas
}

// SetColor repaints the sheet in the new colour and invalidates every cached
// glyph, so no glyph cut from the previous palette can be drawn again.
func (gc *GlyphCanvas) SetColor(color string) {
	if gc.color == color {
		return
	}
	gc.color = color
	gc.render()
	gc.glyphs = nil
}

func (gc *GlyphCanvas) render() {
	ctx := gc.jso.Call("getContext", "2d")
	ctx.Call("clearRect", 0, 0, gc.jso.Get("width").Float(), gc.jso.Get("height").Float())
	col := 0
	row := 1
	for i, c := range glyphs {
		if col == 18 {
			row++
			col = 0
		}
		cellSize := float64(glyphCellSize)
		fontSize := float64(glyphFontSize)
		if i <= 36 {
			fontSize *= .87
		}
		ctx.Call("save")
		ctx.Set("textAlign", "center")
		ctx.Set("font", itoa(int(fontSize))+"px Monaco, Helvetica, Arial, Sans-Serif")
		ctx.Set("shadowColor", "rgba(255,255,255,0.1)")
		ctx.Set("shadowBlur", float64(fontSize)*.50)
		switch c {
		default:
			ctx.Call("translate", cellSize*float64(col)+cellSize/2, cellSize*float64(row)+(fontSize-cellSize))
		case '2', '4', '9':
			ctx.Call("scale", -1, 1)
			ctx.Call("translate", -(cellSize*float64(col) + cellSize/2), cellSize*float64(row)+(fontSize-cellSize))
		}
		for i := 0; i < 3; i++ {
			ctx.Set("fillStyle", gc.color)
			ctx.Call("fillText", string(c), 0, 0)
		}
		ctx.Call("restore")
		col++
	}
}

func (gc *GlyphCanvas) Glyph(gx int, gy int) *js.Object {
	if gc.glyphs == nil {
		gc.glyphs = make(map[int]map[int]*js.Object)
	}
	mx := gc.glyphs[gx]
	if mx == nil {
		mx = make(map[int]*js.Object)
		gc.glyphs[gx] = mx
	}
	my := mx[gy]
	if my == nil {
		my = js.Global.Get("document").Call("createElement", "canvas")
		my.Set("width", glyphCellSize)
		my.Set("height", glyphCellSize)
		ctx := my.Call("getContext", "2d")
		ctx.Call("drawImage", gc.jso, gx, gy, glyphCellSize, glyphCellSize, 0, 0, glyphCellSize, glyphCellSize)
		mx[gy] = my
	}
	return my
}
