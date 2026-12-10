//go:build !windows

// Non-Windows stub: audio capture (ADR-009 M4c) is WASAPI-only for now;
// the agent wires no Provider and the or-audio channel answers
// unsupported.
package audio
