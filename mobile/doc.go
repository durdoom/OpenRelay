// Package mobile exposes the OpenRelay Android host core as a
// gomobile-bindable API (ADR-006).
//
// The security-critical core is shared with the desktop agent unchanged:
// device identity (Ed25519, TOFU + challenge signing), argon2id device
// passwords, the session manager (offer/answer, DataChannel, frame
// chunking, input authorization + audit) and the frame/input protocols.
// This package wraps them for an Android host process and confines the
// JNI surface to the seams ADR-006 §1 defines:
//
//   - Capture (Kotlin → Go): MediaProjection frames are handed to
//     Host.Frame as RGBA_8888 buffers; a bridge source feeds the unchanged
//     capture/session pipeline.
//   - Injection (Go → Kotlin): the Injector interface is implemented in
//     Kotlin (accessibility dispatchGesture + IME); the pointer mapper in
//     this package applies the ADR-006 §1 mapping table on top of the
//     input.Event protocol (ADR-004).
//   - Consent (Go → Kotlin): EventListener.OnShareRequested drives the
//     always-assisted accept/decline prompt (ADR-006 §4); sharing only
//     proceeds after Host.SetSharing(true) reports a MediaProjection grant.
//   - Actions (ADR-006 §5): ActionRequest/ActionResult wire structs,
//     validation, and ActionExecutor dispatch live here.
//
// The package builds on desktop platforms (go build ./... stays green);
// the JNI glue itself is gomobile-generated at build time and never
// checked in. Unlike the desktop agent, Android has no -mode flag: hosts
// are always assisted (ADR-006 §4), so hello always carries mode=assisted
// and input control is granted per share, only while the accessibility
// control service is on.
//
// Host-side wiring status: the session core routes §5 action envelopes
// ({"kind":"action"}) and the §1 keydown-with-code-point extension
// (input events with "text") through Host.DispatchAction and the pointer
// mapper respectively. What remains for the M7 finalization milestone is
// the controller side — the web client does not yet send action
// envelopes or resolved code points (the physical-code table above stays
// the fallback), and install-apk needs the file-transfer path (an
// explicit error envelope is returned until then).
package mobile
