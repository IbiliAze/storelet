// Package domain holds what storelet is about: buckets, keys, the files under
// them, and the rules a file must meet. It imports only the standard library
// and does no I/O. A value that breaks a rule cannot be built, so nothing
// downstream has to check again.
package domain
