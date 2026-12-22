package inventory

import "context"

// Whether a list of this index is complete (contract v46).

// Announced reports whether file changes the replicator announced (Expect)
// still wait for the scanner: the folder is then ahead of the index.
func (ix *Index) Announced(ctx context.Context, shareID string) (bool, error) {
	var n int
	err := ix.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM expect WHERE share_id = ? AND kind <> 'dir')`, shareID).Scan(&n)
	return n == 1, err
}

// OwnEdits reports whether this node itself changed or deleted a file of
// shareID below folder ("" = the whole share) with a path after after and
// up to through ("" = to the end).
func (ix *Index) OwnEdits(ctx context.Context, shareID, folder, after, through string) (bool, error) {
	// SelfKey sorts before node IDs, so an own counter comes first.
	q := `SELECT EXISTS (SELECT 1 FROM entries WHERE share_id = ? AND path > ? AND kind = 'file' AND version LIKE ?`
	args := []any{shareID, after, SelfKey + ":%"}
	if folder != "" {
		q += ` AND path > ? AND path < ?` // as FilesBelow
		args = append(args, folder+"/", folder+"0")
	}
	if through != "" {
		q += ` AND path <= ?`
		args = append(args, through)
	}
	var n int
	err := ix.db.QueryRowContext(ctx, q+`)`, args...).Scan(&n)
	return n == 1, err
}
