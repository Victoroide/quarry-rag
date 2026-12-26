package domain

// Attachment is a file that a message carries. Its content is not read.
type Attachment struct {
	Name string `json:"name"` // without a path, for a message without a name its subject, or empty
	Type string `json:"type"`
	Size int    `json:"size"` // in bytes, without the coding of the message
}
