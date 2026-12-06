// Package prompteval is the offline fixture contract for management and review
// prompt scenarios. It is a development test tool: it does not add a production
// command, a module dependency, or a runtime config.
//
// Each case keeps the model-visible instruction, the visible evidence, and the
// scoring assertions in separate files. Assertions and harness markers never
// enter the model context. Absolute paths are temporary values created by a
// test run; they are not part of the versioned fixtures.
package prompteval
