// Package workspace will carry a project into a guest and bring only a patch
// back.
//
// A fresh clone goes in, never the owner's working copy. The patch that comes
// back is hostile input: it is read without running anything from it, checked,
// and applied to a staging branch only when the owner says so.
package workspace
