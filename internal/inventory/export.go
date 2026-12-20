package inventory

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"time"

	apiv1 "eridian/api/v1"
)

// ErrUpToDate is returned for a delta whose base is the current generation.
var ErrUpToDate = errors.New("inventory: base generation is current")

// Inventory returns the share's inventory document: full when base is 0,
// otherwise a delta of everything changed after base (tombstones included).
// It loads every entry into memory; prefer WriteInventory for large shares.
func (ix *Index) Inventory(ctx context.Context, nodeID, shareID string, base uint64) (*apiv1.Inventory, error) {
	var inv apiv1.Inventory
	entries := []apiv1.InventoryEntry{}
	err := ix.export(ctx, nodeID, shareID, base, false, func(h *apiv1.Inventory) error {
		inv = *h
		return nil
	}, func(e apiv1.InventoryEntry) error {
		entries = append(entries, e)
		return nil
	})
	if err != nil {
		return nil, err
	}
	inv.Entries = entries
	return &inv, nil
}

// WriteInventory streams the same document as Inventory to w as JSON with
// memory bounded per entry, read from one consistent index snapshot.
func (ix *Index) WriteInventory(ctx context.Context, w io.Writer, nodeID, shareID string, base uint64) error {
	return ix.WriteInventoryWith(ctx, w, nodeID, shareID, base, false)
}

// WriteInventoryWith is WriteInventory; with tombstones a full document
// also lists deleted paths (Inventory.Tombstones, card 24).
func (ix *Index) WriteInventoryWith(ctx context.Context, w io.Writer, nodeID, shareID string, base uint64, tombstones bool) error {
	bw := bufio.NewWriterSize(w, 64<<10)
	first := true
	err := ix.export(ctx, nodeID, shareID, base, tombstones, func(h *apiv1.Inventory) error {
		h.Entries = []apiv1.InventoryEntry{}
		b, err := json.Marshal(h)
		if err != nil {
			return err
		}
		// Entries is the last field: emit everything up to its "[".
		b = bytes.TrimSuffix(b, []byte("]}"))
		_, err = bw.Write(b)
		return err
	}, func(e apiv1.InventoryEntry) error {
		b, err := json.Marshal(e)
		if err != nil {
			return err
		}
		if !first {
			bw.WriteByte(',')
		}
		first = false
		_, err = bw.Write(b)
		return err
	})
	if err != nil {
		return err
	}
	bw.WriteString("]}\n")
	return bw.Flush()
}

func (ix *Index) export(ctx context.Context, nodeID, shareID string, base uint64, tombstones bool, head func(*apiv1.Inventory) error, each func(apiv1.InventoryEntry) error) error {
	if err := apiv1.ValidateID(nodeID, apiv1.PrefixNode); err != nil {
		return err
	}
	tx, err := ix.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	st, err := shareState(ctx, tx, shareID)
	if err != nil {
		return err
	}
	if !st.Complete || st.Generation == 0 {
		return apiv1.Errorf(apiv1.CodeUnavailable, "initial scan of share %s has not completed", shareID)
	}
	switch {
	case base == 0:
	case base == st.Generation:
		return ErrUpToDate
	case base > st.Generation:
		return apiv1.Errorf(apiv1.CodeFailedPrecondition, "base generation %d is ahead of current %d; request a full inventory", base, st.Generation).WithField("base_generation")
	case base < st.DeltaFloor:
		return apiv1.Errorf(apiv1.CodeFailedPrecondition, "base generation %d predates retained history (floor %d); request a full inventory", base, st.DeltaFloor).WithField("base_generation")
	}
	scanned := st.UpdatedAt
	if scanned.IsZero() {
		scanned = time.Now().UTC()
	}
	h := &apiv1.Inventory{
		Schema: apiv1.SchemaInventory, NodeID: nodeID, ShareID: shareID,
		Generation: st.Generation, Full: base == 0, BaseGeneration: base,
		ScannedAt: scanned.Truncate(time.Millisecond), Tombstones: base == 0 && tombstones, Seq: st.Seq,
	}
	if err := head(h); err != nil {
		return err
	}
	args := []any{shareID}
	q := `SELECT ` + rowCols + ` FROM entries WHERE share_id = ? AND deleted = 0 ORDER BY path`
	if tombstones {
		q = `SELECT ` + rowCols + ` FROM entries WHERE share_id = ? ORDER BY path`
	}
	if base != 0 {
		q = `SELECT ` + rowCols + ` FROM entries WHERE share_id = ? AND gen > ? ORDER BY path`
		args = append(args, int64(base))
	}
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			return err
		}
		e := r.Entry()
		e.Version = ToWire(r.Version, nodeID)
		if err := each(e); err != nil {
			return err
		}
	}
	return rows.Err()
}

// Entry converts a row into its wire form.
func (r Row) Entry() apiv1.InventoryEntry {
	if r.Deleted {
		return apiv1.InventoryEntry{Path: r.Path, Kind: r.Kind, Deleted: true, Seq: r.Seq}
	}
	return apiv1.InventoryEntry{
		Path: r.Path, Kind: r.Kind, Size: r.Size, Mode: r.Mode,
		ModTime: time.Unix(0, r.MtimeNs).UTC(), Hash: r.Hash, Target: r.Target, Seq: r.Seq,
	}
}
