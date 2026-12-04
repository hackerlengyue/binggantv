package mpvbackend

import (
	"testing"

	"binggantv/internal/player"
)

func TestMediaOptionsPreserveContainerRotationMetadata(t *testing.T) {
	opts := mediaOptions(player.BackendOpenRequest{URL: "http://example.test/portrait.mp4"})
	if got := mustOption(t, opts, "video-rotate"); got != "0" {
		t.Fatalf("video-rotate = %q, want 0 to preserve container rotation metadata", got)
	}
	if got := mustOption(t, opts, "vf"); got != "" {
		t.Fatalf("initial neutral vf = %q, want empty", got)
	}
}

func TestRotationMetadataCompositionAndReset(t *testing.T) {
	for _, tc := range []struct {
		name            string
		containerRotate int
		transform       player.VideoTransform
		wantVF          string
		wantW, wantH    int
	}{
		// Landscape-coded 1920x1080 portrait phone video with 90° CW display matrix.
		{
			name: "container_90_initial_upright_portrait", containerRotate: 90,
			transform: player.VideoTransform{RotateDeg: 0},
			wantVF:    "transpose=dir=clock",
			wantW:     1080, wantH: 1920,
		},
		{
			name: "container_90_plus_manual_90_is_180_landscape", containerRotate: 90,
			transform: player.VideoTransform{RotateDeg: 90},
			wantVF:    "hflip,vflip",
			wantW:     1920, wantH: 1080,
		},
		{
			name: "container_90_plus_manual_180_is_270_portrait", containerRotate: 90,
			transform: player.VideoTransform{RotateDeg: 180},
			wantVF:    "transpose=dir=cclock",
			wantW:     1080, wantH: 1920,
		},
		{
			name: "container_90_plus_manual_270_is_0_landscape", containerRotate: 90,
			transform: player.VideoTransform{RotateDeg: 270},
			wantVF:    "",
			wantW:     1920, wantH: 1080,
		},
		{
			name: "container_90_with_display_flip_h_swaps_to_pre_rotation_vflip", containerRotate: 90,
			transform: player.VideoTransform{RotateDeg: 0, FlipH: true},
			wantVF:    "vflip,transpose=dir=clock",
			wantW:     1080, wantH: 1920,
		},
		{
			name: "container_90_with_display_flip_v_swaps_to_pre_rotation_hflip", containerRotate: 90,
			transform: player.VideoTransform{RotateDeg: 0, FlipV: true},
			wantVF:    "hflip,transpose=dir=clock",
			wantW:     1080, wantH: 1920,
		},
		// Landscape-coded 1920x1080 portrait phone video with 270° (-90°) display matrix.
		{
			name: "container_270_initial_upright_portrait", containerRotate: 270,
			transform: player.VideoTransform{RotateDeg: 0},
			wantVF:    "transpose=dir=cclock",
			wantW:     1080, wantH: 1920,
		},
		{
			name: "container_270_plus_manual_90_is_0_landscape", containerRotate: 270,
			transform: player.VideoTransform{RotateDeg: 90},
			wantVF:    "",
			wantW:     1920, wantH: 1080,
		},
		{
			name: "container_270_plus_manual_180_is_90_portrait", containerRotate: 270,
			transform: player.VideoTransform{RotateDeg: 180},
			wantVF:    "transpose=dir=clock",
			wantW:     1080, wantH: 1920,
		},
		{
			name: "container_270_plus_manual_270_is_180_landscape", containerRotate: 270,
			transform: player.VideoTransform{RotateDeg: 270},
			wantVF:    "hflip,vflip",
			wantW:     1920, wantH: 1080,
		},
		{
			name: "container_neg90_normalized_to_270_portrait", containerRotate: -90,
			transform: player.VideoTransform{RotateDeg: 0},
			wantVF:    "transpose=dir=cclock",
			wantW:     1080, wantH: 1920,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := player.BackendOpenRequest{VideoTransform: tc.transform}
			if got := videoFilterChainForRotation(req, tc.containerRotate); got != tc.wantVF {
				t.Fatalf("videoFilterChainForRotation(..., %d) = %q, want %q", tc.containerRotate, got, tc.wantVF)
			}
			_, _, totalRotate := composeVideoTransform(tc.containerRotate, tc.transform)
			gotW, gotH := frameDisplaySize(1920, 1080, 1920, 1080, 1920, 1080, totalRotate)
			if gotW != tc.wantW || gotH != tc.wantH {
				t.Fatalf("effective display size = (%d,%d), want (%d,%d)", gotW, gotH, tc.wantW, tc.wantH)
			}
		})
	}
}

func TestResolveFrameDisplaySizePreservesPortraitRotationWithoutDoubleSwap(t *testing.T) {
	tests := []struct {
		name                                            string
		outDW, outDH, outW, outH, outRotate             int
		paramsDW, paramsDH, paramsW, paramsH, paramsRot int
		fallbackW, fallbackH, decRotate                 int
		manualTransform                                 player.VideoTransform
		wantW, wantH                                    int
		wantTargetW, wantTargetH                        int
	}{
		{
			name:     "pre_filter_params_90_yields_portrait_and_portrait_render_target",
			paramsDW: 1920, paramsDH: 1080, paramsW: 1920, paramsH: 1080, paramsRot: 90,
			fallbackW: 1920, fallbackH: 1080, decRotate: 90,
			wantW: 1080, wantH: 1920,
			wantTargetW: 608, wantTargetH: 1080,
		},
		{
			name:  "unapplied_vo_rotation_90_in_video_out_params_swaps_to_portrait",
			outDW: 1920, outDH: 1080, outW: 1920, outH: 1080, outRotate: 90,
			paramsDW: 1920, paramsDH: 1080, paramsW: 1920, paramsH: 1080, paramsRot: 90,
			fallbackW: 1920, fallbackH: 1080, decRotate: 90,
			wantW: 1080, wantH: 1920,
			wantTargetW: 608, wantTargetH: 1080,
		},
		{
			name:  "unapplied_vo_rotation_270_in_video_out_params_swaps_to_portrait",
			outDW: 1920, outDH: 1080, outW: 1920, outH: 1080, outRotate: 270,
			paramsDW: 1920, paramsDH: 1080, paramsW: 1920, paramsH: 1080, paramsRot: 270,
			fallbackW: 1920, fallbackH: 1080, decRotate: 270,
			wantW: 1080, wantH: 1920,
			wantTargetW: 608, wantTargetH: 1080,
		},
		{
			name:  "already_rotated_out_params_keeps_portrait_without_double_swap",
			outDW: 1080, outDH: 1920, outW: 1080, outH: 1920, outRotate: 0,
			paramsDW: 1920, paramsDH: 1080, paramsW: 1920, paramsH: 1080, paramsRot: 90,
			fallbackW: 1920, fallbackH: 1080, decRotate: 90,
			wantW: 1080, wantH: 1920,
			wantTargetW: 608, wantTargetH: 1080,
		},
		{
			name:  "manual_90_on_container_90_produces_180_landscape",
			outDW: 1920, outDH: 1080, outW: 1920, outH: 1080, outRotate: 0,
			paramsDW: 1920, paramsDH: 1080, paramsW: 1920, paramsH: 1080, paramsRot: 0,
			fallbackW: 1920, fallbackH: 1080, decRotate: 90,
			manualTransform: player.VideoTransform{RotateDeg: 90},
			wantW:           1920, wantH: 1080,
			wantTargetW: 1920, wantTargetH: 1080,
		},
		{
			name:     "missing_out_params_container_90_plus_manual_90_reports_landscape_1920x1080",
			paramsDW: 1920, paramsDH: 1080, paramsW: 1920, paramsH: 1080, paramsRot: 0,
			fallbackW: 1920, fallbackH: 1080, decRotate: 90,
			manualTransform: player.VideoTransform{RotateDeg: 90},
			wantW:           1920, wantH: 1080,
			wantTargetW: 1920, wantTargetH: 1080,
		},
		{
			name:     "missing_out_params_container_90_plus_manual_0_reports_portrait_1080x1920",
			paramsDW: 1920, paramsDH: 1080, paramsW: 1920, paramsH: 1080, paramsRot: 0,
			fallbackW: 1920, fallbackH: 1080, decRotate: 90,
			manualTransform: player.VideoTransform{RotateDeg: 0},
			wantW:           1080, wantH: 1920,
			wantTargetW: 608, wantTargetH: 1080,
		},
		{
			name:     "missing_out_params_container_0_plus_manual_90_reports_portrait_1080x1920",
			paramsDW: 1920, paramsDH: 1080, paramsW: 1920, paramsH: 1080, paramsRot: 0,
			fallbackW: 1920, fallbackH: 1080, decRotate: 0,
			manualTransform: player.VideoTransform{RotateDeg: 90},
			wantW:           1080, wantH: 1920,
			wantTargetW: 608, wantTargetH: 1080,
		},
		{
			name:     "missing_out_params_container_90_plus_manual_180_reports_portrait_1080x1920",
			paramsDW: 1920, paramsDH: 1080, paramsW: 1920, paramsH: 1080, paramsRot: 0,
			fallbackW: 1920, fallbackH: 1080, decRotate: 90,
			manualTransform: player.VideoTransform{RotateDeg: 180},
			wantW:           1080, wantH: 1920,
			wantTargetW: 608, wantTargetH: 1080,
		},
		{
			name:     "missing_out_params_container_90_plus_manual_270_reports_landscape_1920x1080",
			paramsDW: 1920, paramsDH: 1080, paramsW: 1920, paramsH: 1080, paramsRot: 0,
			fallbackW: 1920, fallbackH: 1080, decRotate: 90,
			manualTransform: player.VideoTransform{RotateDeg: 270},
			wantW:           1920, wantH: 1080,
			wantTargetW: 1920, wantTargetH: 1080,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotW, gotH := resolveFrameDisplaySize(
				tc.outDW, tc.outDH, tc.outW, tc.outH, tc.outRotate,
				tc.paramsDW, tc.paramsDH, tc.paramsW, tc.paramsH, tc.paramsRot,
				tc.fallbackW, tc.fallbackH, tc.decRotate,
				tc.manualTransform,
			)
			if gotW != tc.wantW || gotH != tc.wantH {
				t.Fatalf("resolveFrameDisplaySize() = (%d,%d), want (%d,%d)", gotW, gotH, tc.wantW, tc.wantH)
			}
			targetW, targetH := renderTargetForDisplay(gotW, gotH, 0, 0, 0)
			if targetW != tc.wantTargetW || targetH != tc.wantTargetH {
				t.Fatalf("renderTargetForDisplay(%d,%d) = (%d,%d), want (%d,%d)", gotW, gotH, targetW, targetH, tc.wantTargetW, tc.wantTargetH)
			}
		})
	}
}

func TestRotationStateInterleavedTransformDuringTakeoverNeverDropsUserTransform(t *testing.T) {
	t.Run("user_transform_arrives_while_poll_reads_decoder_rotation", func(t *testing.T) {
		var st rotationState
		st.reset()
		req := player.BackendOpenRequest{URL: "http://example.test/portrait.mp4"}

		// pollStats begins before SetVideoTransform and reads container 90°.
		startGen := st.vfGen
		sample := rotationSample{
			decRotate:          90,
			hasDecRotate:       true,
			paramsRotate:       90,
			hasParamsRotate:    true,
			unappliedOutRotate: 90,
		}

		// User applies +90° + FlipH while pollStats is unlocked.
		req.VideoTransform = player.VideoTransform{RotateDeg: 90, FlipH: true, Zoom: 1}
		needRotateNo, manualVF := st.applyManualTransform(req)
		if needRotateNo {
			t.Fatalf("needRotateNo = true before sourceRotate was discovered, want false")
		}
		if manualVF != "hflip,transpose=dir=clock" {
			t.Fatalf("manualVF = %q, want hflip,transpose=dir=clock", manualVF)
		}

		// pollStats finishes under openMu+mu and takes over container rotation
		// using the latest req, composing container 90° + user (90°, FlipH).
		applyRotateNo, applyVF, stale, nextVF := st.reconcilePoll(req, startGen, sample)
		if !applyRotateNo || !applyVF || !stale {
			t.Fatalf("reconcilePoll() = (rotateNo=%v, applyVF=%v, stale=%v), want all true", applyRotateNo, applyVF, stale)
		}
		wantVF := videoFilterChainForRotation(req, 90)
		if nextVF != wantVF {
			t.Fatalf("nextVF = %q, want composed %q (user transform must not be dropped)", nextVF, wantVF)
		}
		if !st.filterOwnsSourceRotate || st.sourceRotate != 90 {
			t.Fatalf("state after takeover = (%d, owns=%v), want (90, true)", st.sourceRotate, st.filterOwnsSourceRotate)
		}
	})

	t.Run("stale_params_rotate_zero_after_concurrent_takeover_cannot_clobber_vf", func(t *testing.T) {
		st := rotationState{sourceRotate: 90, filterOwnsSourceRotate: false, vfGen: 1}
		req := player.BackendOpenRequest{URL: "http://example.test/portrait.mp4"}

		// pollStats captures startGen=1 while filterOwnsSourceRotate is still false.
		startGen := st.vfGen

		// Concurrently, SetVideoTransform takes over rotation and writes video-rotate=no,
		// causing mpv's video-params/rotate to drop to 0 (with no video-dec-params/rotate).
		req.VideoTransform = player.VideoTransform{RotateDeg: 90, Zoom: 1}
		needRotateNo, manualVF := st.applyManualTransform(req)
		if !needRotateNo || manualVF != "hflip,vflip" {
			t.Fatalf("applyManualTransform() = (rotateNo=%v, vf=%q), want (true, hflip,vflip)", needRotateNo, manualVF)
		}

		// pollStats observes video-params/rotate=0 without video-dec-params/rotate.
		sample := rotationSample{
			hasDecRotate:    false,
			paramsRotate:    0,
			hasParamsRotate: true,
		}
		applyRotateNo, applyVF, stale, nextVF := st.reconcilePoll(req, startGen, sample)
		if applyRotateNo || applyVF || !stale || nextVF != "" {
			t.Fatalf("reconcilePoll() = (rotateNo=%v, applyVF=%v, stale=%v, vf=%q), want (false, false, true, \"\")", applyRotateNo, applyVF, stale, nextVF)
		}
		if st.sourceRotate != 90 || !st.filterOwnsSourceRotate {
			t.Fatalf("stale video-params/rotate=0 corrupted rotationState to (%d, owns=%v)", st.sourceRotate, st.filterOwnsSourceRotate)
		}
	})

	t.Run("user_transform_without_dec_params_defers_takeover_to_next_clean_poll", func(t *testing.T) {
		var st rotationState
		st.reset()
		req := player.BackendOpenRequest{URL: "http://example.test/portrait.mp4"}

		startGen := st.vfGen
		req.VideoTransform = player.VideoTransform{RotateDeg: 90, Zoom: 1}
		st.applyManualTransform(req)

		// First poll saw paramsRotate=90 during the concurrent write (no decRotate):
		// marks staleSample so the immediate follow-up poll samples cleanly.
		sample := rotationSample{hasParamsRotate: true, paramsRotate: 90, unappliedOutRotate: 90}
		applyRotateNo, applyVF, stale, _ := st.reconcilePoll(req, startGen, sample)
		if applyRotateNo || applyVF || !stale {
			t.Fatalf("interleaved poll = (rotateNo=%v, applyVF=%v, stale=%v), want (false, false, true)", applyRotateNo, applyVF, stale)
		}

		// Immediate follow-up poll starts at the new vfGen and cleanly composes 90°+90°=180°.
		applyRotateNo, applyVF, stale, nextVF := st.reconcilePoll(req, st.vfGen, sample)
		if !applyRotateNo || !applyVF || stale || nextVF != "hflip,vflip" {
			t.Fatalf("clean follow-up poll = (rotateNo=%v, applyVF=%v, stale=%v, vf=%q), want (true, true, false, hflip,vflip)", applyRotateNo, applyVF, stale, nextVF)
		}
	})

	t.Run("stale_intermediate_0_90_0_sample_preserves_published_landscape_size", func(t *testing.T) {
		st := rotationState{sourceRotate: 0, filterOwnsSourceRotate: false, vfGen: 1}
		publishedW, publishedH := 1920, 1080

		// User rotates 0° -> 90°; poll begins at this generation and samples
		// while video-out-params is missing, yielding intermediate 1080x1920.
		req90 := player.BackendOpenRequest{
			URL:            "http://example.test/landscape.mp4",
			VideoTransform: player.VideoTransform{RotateDeg: 90, Zoom: 1},
		}
		st.applyManualTransform(req90)
		startGen := st.vfGen
		sampledW, sampledH := resolveFrameDisplaySize(
			0, 0, 0, 0, 0,
			1920, 1080, 1920, 1080, 0,
			1920, 1080, 0,
			req90.VideoTransform,
		)
		if sampledW != 1080 || sampledH != 1920 {
			t.Fatalf("intermediate 90° fallback = (%d,%d), want (1080,1920)", sampledW, sampledH)
		}

		// Before poll commits, user quickly rotates back 90° -> 0°.
		req0 := req90
		req0.VideoTransform = player.VideoTransform{RotateDeg: 0, Zoom: 1}
		st.applyManualTransform(req0)

		sample := rotationSample{hasDecRotate: true, decRotate: 0}
		applyRotateNo, applyVF, stale, _ := st.reconcilePoll(req0, startGen, sample)
		if applyRotateNo || applyVF || !stale {
			t.Fatalf("stale 0->90->0 reconcilePoll = (rotateNo=%v, applyVF=%v, stale=%v), want (false, false, true)", applyRotateNo, applyVF, stale)
		}
		gotW, gotH := preserveStaleDisplaySize(publishedW, publishedH, sampledW, sampledH, stale)
		if gotW != 1920 || gotH != 1080 {
			t.Fatalf("preserveStaleDisplaySize() = (%d,%d), want preserved landscape (1920,1080)", gotW, gotH)
		}
		if initW, initH := preserveStaleDisplaySize(0, 0, sampledW, sampledH, stale); initW != 0 || initH != 0 {
			t.Fatalf("preserveStaleDisplaySize(0, 0, ...) on stale sample = (%d,%d), want (0,0)", initW, initH)
		}

		// Follow-up clean poll starts at current vfGen and reports landscape 1920x1080.
		freshW, freshH := resolveFrameDisplaySize(
			0, 0, 0, 0, 0,
			1920, 1080, 1920, 1080, 0,
			1920, 1080, 0,
			req0.VideoTransform,
		)
		applyRotateNo, applyVF, stale, _ = st.reconcilePoll(req0, st.vfGen, sample)
		if applyRotateNo || applyVF || stale {
			t.Fatalf("clean follow-up reconcilePoll = (rotateNo=%v, applyVF=%v, stale=%v), want all false", applyRotateNo, applyVF, stale)
		}
		gotW, gotH = preserveStaleDisplaySize(publishedW, publishedH, freshW, freshH, stale)
		if gotW != 1920 || gotH != 1080 {
			t.Fatalf("clean follow-up display size = (%d,%d), want (1920,1080)", gotW, gotH)
		}
	})
}
