// Package archivepolicy holds the journal size bound that the session archiver and the hosted launcher share.
package archivepolicy

// MaxJournalSize is the bound the user set: a journal of this size is in bound, one byte more is not.
//
// Example: a 100 MiB transcript is kept as is; a 150 MiB one is archived.
const MaxJournalSize = 100 << 20
