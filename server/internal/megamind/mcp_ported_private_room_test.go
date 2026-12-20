//go:build testing

package megamind_test

// Private room channels: the migration and the start-up repair of rows an
// older hub left on the group channel. Posting into a room was the v7
// envelope's (gone); the rows it left must stay private.
