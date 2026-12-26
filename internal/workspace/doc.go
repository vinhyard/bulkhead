// Package workspace carries a project into a guest and brings only a patch
// back.
//
// A fresh clone goes in, never the owner's working copy. The patch that comes
// back is hostile input, so Git never reads it: this package parses it, applies
// it to the files the run started from, and gives Git only finished files. Git
// runs without hooks or filters throughout.
//
// The project itself is not written to until the owner lands a run or its notes.
// Landing makes one new branch and touches no working copy.
package workspace
