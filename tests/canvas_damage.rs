//! Damage-rectangle rendering for the canvas backend.
//!
//! These tests run entirely on SDL's software renderer (a surface-backed
//! canvas needs no window), so they exercise the real upload, clipping and
//! state-restoration paths offline. They cover:
//! - primitives outside the damage are skipped and ones crossing it clipped,
//!   while the canvas's clip rect and blend mode are restored,
//! - the caller's own clip survives a frame whose primitives miss the damage,
//! - a whole-texture upload followed by a partial one on a texture that changed
//!   size between frames replaces the old texture rather than corrupting it.
#![cfg(feature = "canvas-backend")]

use egui::epaint::{ImageDelta, Primitive};
use egui::Rect as ERect;
use egui::{ClippedPrimitive, Color32, ColorImage, TextureId, TexturesDelta};
use egui_sdl2::canvas::Painter;
use sdl2::pixels::PixelFormatEnum;
use sdl2::rect::Rect;
use sdl2::render::{BlendMode, Canvas};
use sdl2::surface::{Surface, SurfaceContext};

const SIDE: u32 = 64;
const FORMAT: PixelFormatEnum = PixelFormatEnum::ABGR8888;

/// A software-rendered canvas and the painter painting into it.
struct Harness {
    canvas: Canvas<Surface<'static>>,
    painter: Painter<SurfaceContext<'static>>,
}

impl Harness {
    fn new() -> Self {
        let surface = Surface::new(SIDE, SIDE, FORMAT).expect("a 32-bit surface");
        let canvas = Canvas::from_surface(surface).expect("SDL's software renderer");
        let painter = Painter::for_surface_with_format(&canvas, FORMAT);
        Self { canvas, painter }
    }

    /// The frame's raw pixels, one `u8` per channel in the surface's own order.
    fn pixels(&self) -> Vec<u8> {
        let surface = self.canvas.surface();
        surface.without_lock().expect("owned pixels").to_vec()
    }

    /// One pixel as RGBA.
    fn pixel(&self, x: usize, y: usize) -> [u8; 4] {
        let surface = self.canvas.surface();
        let pitch = surface.pitch() as usize;
        let at = y * pitch + x * 4;
        let bytes = &surface.without_lock().expect("owned pixels")[at..at + 4];
        // ABGR8888 holds R, G, B, A in that byte order on little-endian.
        [bytes[0], bytes[1], bytes[2], bytes[3]]
    }

    fn destroy(mut self) {
        self.painter.destroy();
    }
}

/// An axis-aligned untextured fill of `rect`, in `colour` — the shape egui
/// tessellates into a single quad the painter blits.
fn fill_job(rect: ERect, colour: Color32) -> ClippedPrimitive {
    let mesh = egui::Mesh {
        indices: vec![0, 1, 2, 0, 2, 3],
        vertices: vec![
            egui::epaint::Vertex {
                pos: rect.left_top(),
                uv: egui::epaint::WHITE_UV,
                color: colour,
            },
            egui::epaint::Vertex {
                pos: rect.right_top(),
                uv: egui::epaint::WHITE_UV,
                color: colour,
            },
            egui::epaint::Vertex {
                pos: rect.right_bottom(),
                uv: egui::epaint::WHITE_UV,
                color: colour,
            },
            egui::epaint::Vertex {
                pos: rect.left_bottom(),
                uv: egui::epaint::WHITE_UV,
                color: colour,
            },
        ],
        texture_id: TextureId::Managed(0),
    };
    ClippedPrimitive {
        clip_rect: ERect::from_min_max(egui::pos2(0.0, 0.0), egui::pos2(SIDE as f32, SIDE as f32)),
        primitive: Primitive::Mesh(mesh),
    }
}

/// A whole-texture delta: every texel `colour`.
fn whole_delta(id: TextureId, size: [usize; 2], colour: Color32) -> (TextureId, ImageDelta) {
    let count = size[0] * size[1];
    let image = ColorImage::new(size, vec![colour; count]);
    (id, ImageDelta::full(image, egui::TextureOptions::NEAREST))
}

/// A delta replacing the `patch`-sized region at `pos`.
fn partial_delta(
    id: TextureId,
    pos: [usize; 2],
    patch: [usize; 2],
    colour: Color32,
) -> (TextureId, ImageDelta) {
    let image = ColorImage::new(patch, vec![colour; patch[0] * patch[1]]);
    (
        id,
        ImageDelta::partial(pos, image, egui::TextureOptions::NEAREST),
    )
}

/// A textured quad over the whole canvas sampling texture `id`, so whatever the
/// texture holds at its texels is what lands on the matching canvas pixels.
fn textured_job(id: TextureId) -> ClippedPrimitive {
    let screen = ERect::from_min_size(egui::Pos2::ZERO, egui::vec2(SIDE as f32, SIDE as f32));
    let uv = ERect::from_min_max(egui::pos2(0.0, 0.0), egui::pos2(1.0, 1.0));
    let v = |pos: egui::Pos2, uv_corner: egui::Pos2| egui::epaint::Vertex {
        pos,
        uv: uv_corner,
        color: Color32::WHITE,
    };
    let mesh = egui::Mesh {
        indices: vec![0, 1, 2, 0, 2, 3],
        vertices: vec![
            v(screen.left_top(), uv.left_top()),
            v(screen.right_top(), uv.right_top()),
            v(screen.right_bottom(), uv.right_bottom()),
            v(screen.left_bottom(), uv.left_bottom()),
        ],
        texture_id: id,
    };
    ClippedPrimitive {
        clip_rect: screen,
        primitive: Primitive::Mesh(mesh),
    }
}

fn run(
    harness: &mut Harness,
    delta: Option<(TextureId, ImageDelta)>,
    jobs: Vec<ClippedPrimitive>,
    damage: Option<Rect>,
) {
    let mut textures_delta = TexturesDelta::default();
    if let Some((id, d)) = delta {
        textures_delta.push(id, d);
    }
    harness
        .painter
        .paint_and_update_textures_within(
            &mut harness.canvas,
            1.0,
            &mut textures_delta,
            jobs,
            damage,
        )
        .expect("a damaged paint into a surface");
    assert!(
        textures_delta.is_empty(),
        "deltas must be drained even when their upload is cropped away"
    );
}

/// A primitive wholly inside the damage paints; the pixels outside the damage
/// keep the canvas's previous contents.
#[test]
fn damage_keeps_pixels_outside_and_paints_inside() {
    let mut h = Harness::new();
    h.canvas
        .set_draw_color(sdl2::pixels::Color::RGB(10, 20, 30));
    h.canvas.clear();

    let ink = Color32::from_rgb(200, 100, 50);
    // A 16x16 fill at (8, 8); damage covers only its top-left 8x8 corner.
    let job = fill_job(
        ERect::from_min_size(egui::pos2(8.0, 8.0), egui::vec2(16.0, 16.0)),
        ink,
    );
    run(&mut h, None, vec![job], Some(Rect::new(8, 8, 8, 8)));

    // Inside the damage, the fill landed.
    assert_eq!(h.pixel(10, 10), [200, 100, 50, 255]);
    // The part of the fill beyond the damage was never written.
    assert_eq!(h.pixel(20, 20), [10, 20, 30, 255]);
    // An untouched corner of the canvas is exactly as it was cleared.
    assert_eq!(h.pixel(60, 60), [10, 20, 30, 255]);
    h.destroy();
}

/// A primitive completely outside the damage is skipped, and the canvas's own
/// clip rect and blend mode are left exactly as the caller set them.
#[test]
fn state_is_restored_after_a_damaged_run() {
    let mut h = Harness::new();
    // The caller's own state on entry: a clip and a non-default blend mode.
    let caller_clip = Rect::new(2, 3, 20, 21);
    h.canvas.set_clip_rect(caller_clip);
    h.canvas.set_blend_mode(BlendMode::None);

    let job = fill_job(
        ERect::from_min_size(egui::pos2(40.0, 40.0), egui::vec2(8.0, 8.0)),
        Color32::from_rgb(9, 9, 9),
    );
    // The damage nowhere near the primitive: every mesh is dropped.
    run(&mut h, None, vec![job], Some(Rect::new(0, 0, 4, 4)));

    assert_eq!(
        h.canvas.clip_rect(),
        sdl2::render::ClippingRect::Some(caller_clip),
        "the caller's clip must survive a frame that set none of its own"
    );
    assert_eq!(
        h.canvas.blend_mode(),
        BlendMode::None,
        "the caller's blend mode must be restored"
    );

    // A run that does draw inside the damage must likewise restore both, after
    // clearing the internal clip it applied while painting.
    let inside = fill_job(
        ERect::from_min_size(egui::pos2(1.0, 1.0), egui::vec2(2.0, 2.0)),
        Color32::from_rgb(7, 7, 7),
    );
    run(&mut h, None, vec![inside], Some(Rect::new(0, 0, 10, 10)));
    assert_eq!(
        h.canvas.clip_rect(),
        sdl2::render::ClippingRect::Some(caller_clip),
        "a clip used internally must not leak after the run"
    );
    assert_eq!(h.canvas.blend_mode(), BlendMode::None);
    h.destroy();
}

/// With no damage at all, the whole primitive paints and the canvas finishes
/// with clipping disabled — the undamaged path must not regress.
#[test]
fn an_undamaged_run_paints_everything_and_clears_its_clip() {
    let mut h = Harness::new();
    h.canvas.set_draw_color(sdl2::pixels::Color::RGB(0, 0, 0));
    h.canvas.clear();

    let job = fill_job(
        ERect::from_min_size(egui::pos2(0.0, 0.0), egui::vec2(SIDE as f32, SIDE as f32)),
        Color32::from_rgb(1, 2, 3),
    );
    run(&mut h, None, vec![job], None);

    assert_eq!(h.pixel(32, 32), [1, 2, 3, 255]);
    assert_eq!(h.canvas.clip_rect(), sdl2::render::ClippingRect::None);
    h.destroy();
}

/// Consecutive frames on one texture: first a whole upload at one size, then a
/// larger whole upload (the atlas grew), then a partial update into the grown
/// texture. The replaced texture must hold the new size and the partial update
/// must land on it rather than the freed one.
#[test]
fn a_grown_texture_is_replaced_and_then_partially_updated() {
    let mut h = Harness::new();
    let id = TextureId::Managed(7);

    // Frame 1: a 16x16 texture, uploaded whole and painted.
    run(
        &mut h,
        Some(whole_delta(id, [16, 16], Color32::from_rgb(10, 10, 10))),
        vec![textured_job(id)],
        None,
    );

    // Frame 2: the atlas grew to 32x32. A whole delta replaces the texture;
    // confine the upload to a damage rect so the crop path runs too.
    let grown = Color32::from_rgb(40, 40, 40);
    run(
        &mut h,
        Some(whole_delta(id, [32, 32], grown)),
        vec![textured_job(id)],
        Some(Rect::new(0, 0, 16, 16)),
    );

    // Frame 3: a partial update of the grown texture, inside a fresh damage.
    // If the old 16x16 texture were still bound, this update would fail to land.
    let patch = Color32::from_rgb(220, 220, 220);
    run(
        &mut h,
        Some(partial_delta(id, [4, 4], [8, 8], patch)),
        vec![textured_job(id)],
        Some(Rect::new(4, 4, 8, 8)),
    );

    // The partial patch landed on the (replaced) grown texture.
    assert_eq!(h.pixel(8, 8), [220, 220, 220, 255]);
    // Texels written by the frame-2 whole upload, inside its damage, remain.
    assert_eq!(h.pixel(2, 2), [40, 40, 40, 255]);
    // The frame-2 damage never reached this texel; frame 3 didn't either, so it
    // must still hold frame 1's contents rather than garbage from the realloc.
    assert_eq!(h.pixel(40, 40), [10, 10, 10, 255]);
    h.destroy();
}

/// A texture delta whose texels all fall outside the damage uploads nothing:
/// the canvas keeps what the previous frame painted even though a delta was
/// "applied" (and drained) this frame.
#[test]
fn an_out_of_damage_texture_delta_leaves_the_canvas_untouched() {
    let mut h = Harness::new();
    let id = TextureId::Managed(3);

    run(
        &mut h,
        Some(whole_delta(id, [16, 16], Color32::from_rgb(30, 30, 30))),
        vec![textured_job(id)],
        None,
    );
    let before = h.pixels();

    // A new whole delta that the damage completely excludes. The texture still
    // has to exist at the requested size, but no texel reaches the canvas.
    run(
        &mut h,
        Some(whole_delta(id, [16, 16], Color32::from_rgb(90, 90, 90))),
        // No primitives either: nothing may touch the framebuffer.
        Vec::new(),
        Some(Rect::new(48, 48, 8, 8)),
    );
    assert_eq!(h.pixels(), before);

    // And a subsequent undamaged partial update still finds a live texture.
    let patch = Color32::from_rgb(70, 70, 70);
    run(
        &mut h,
        Some(partial_delta(id, [0, 0], [4, 4], patch)),
        vec![textured_job(id)],
        None,
    );
    assert_eq!(h.pixel(2, 2), [70, 70, 70, 255]);
    h.destroy();
}

/// `set_texture_within` with a damage that cuts a partial delta uploads only
/// the intersecting rows and columns. The texture is canvas-sized, so texels
/// and canvas pixels are 1:1 and the crop is readable straight off a later,
/// undamaged full paint.
#[test]
fn a_crossing_partial_upload_is_cropped_to_the_damage() {
    let mut h = Harness::new();
    let id = TextureId::Managed(11);
    let base = Color32::from_rgb(5, 5, 5);
    let bright = Color32::from_rgb(250, 250, 250);

    // Frame 1: a canvas-sized base texture painted over the whole surface.
    run(
        &mut h,
        Some(whole_delta(id, [SIDE as usize, SIDE as usize], base)),
        vec![textured_job(id)],
        None,
    );

    // Frame 2: an 8x8 bright patch at (4,4), but the damage keeps only its
    // top-left 4x4. No primitives, so the framebuffer is untouched this frame —
    // this isolates the upload path.
    run(
        &mut h,
        Some(partial_delta(id, [4, 4], [8, 8], bright)),
        Vec::new(),
        Some(Rect::new(4, 4, 4, 4)),
    );

    // Frame 3: paint the texture whole so every texel becomes a canvas pixel.
    run(&mut h, None, vec![textured_job(id)], None);

    // Inside both the patch and the damage: the upload landed.
    assert_eq!(h.pixel(5, 5), [250, 250, 250, 255]);
    // Inside the patch but outside the damage: the cropped upload skipped it,
    // so the base texel survived rather than turning bright.
    assert_eq!(h.pixel(10, 10), [5, 5, 5, 255]);
    // Outside the patch entirely: untouched.
    assert_eq!(h.pixel(1, 1), [5, 5, 5, 255]);
    h.destroy();
}

/// A frame with no primitives inside the damage never touches the caller's own
/// clip — checked directly through the painter's primitive entry point too.
#[test]
fn paint_primitives_with_no_hit_keeps_the_callers_clip() {
    let mut h = Harness::new();
    let caller_clip = Rect::new(30, 30, 10, 10);
    h.canvas.set_clip_rect(caller_clip);

    let job = fill_job(
        ERect::from_min_size(egui::pos2(0.0, 0.0), egui::vec2(5.0, 5.0)),
        Color32::WHITE,
    );
    h.painter
        .paint_primitives_within(&mut h.canvas, 1.0, vec![job], Some(Rect::new(50, 50, 5, 5)));

    assert_eq!(
        h.canvas.clip_rect(),
        sdl2::render::ClippingRect::Some(caller_clip)
    );
    h.destroy();
}
