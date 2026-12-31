package driver

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"

	"github.com/eslizn/cbs/engine/format"
	"github.com/eslizn/cbs/engine/pager"
	"github.com/eslizn/cbs/errs"
	"github.com/eslizn/cbs/exec"
	"github.com/eslizn/cbs/sql/ast"
	"github.com/eslizn/cbs/vtab"
)

func (s *Stmt) execSavepoint(ctx context.Context, statement *ast.SavepointStmt) (driver.Result, error) {
	s.conn.mu.Lock()
	defer s.conn.mu.Unlock()
	name := strings.ToLower(statement.Name)
	switch statement.Kind {
	case "SAVEPOINT":
		if s.conn.wpager == nil {
			return nil, errors.New("cbs: cannot SAVEPOINT on read-only connection")
		}
		if queryOnly, _ := s.conn.runtime.Pragma("query_only"); queryOnly.Int != 0 {
			return nil, errs.New(errs.ReadOnly, "attempt to write a readonly database")
		}
		startedTx := false
		if s.conn.openTx == nil {
			tx, err := s.conn.wpager.Begin(ctx, pager.TxWrite)
			if err != nil {
				return nil, err
			}
			s.conn.openTx = tx
			s.conn.savepointOwnsTx = true
			startedTx = true
		}
		if err := s.conn.openTx.Savepoint(name); err != nil {
			if startedTx {
				_ = s.conn.openTx.Rollback()
				s.conn.openTx = nil
				s.conn.savepointOwnsTx = false
			}
			return nil, err
		}
		if startedTx && s.conn.cbs != nil {
			s.conn.cbs.activeTx.Store(1)
		}
		s.conn.savepoints = append(s.conn.savepoints, name)
		s.conn.runtime.PushTransaction("savepoint:" + name)
		s.notifyVtabSavepoint("savepoint", name)
		return &ExecResult{}, nil
	case "ROLLBACK TO":
		index := findDriverSavepoint(s.conn.savepoints, name)
		if index < 0 || s.conn.openTx == nil {
			return nil, fmt.Errorf("no such savepoint: %s", statement.Name)
		}
		if err := s.conn.openTx.RollbackTo(name); err != nil {
			return nil, err
		}
		for len(s.conn.savepoints) > index+1 {
			s.conn.savepoints = s.conn.savepoints[:len(s.conn.savepoints)-1]
			s.conn.runtime.PopTransaction()
		}
		s.restoreCatalogAfterStatement(ctx, s.conn.openTx.AsReader())
		s.conn.schemaVersion++
		s.notifyVtabSavepoint("rollbackto", name)
		return &ExecResult{}, nil
	case "RELEASE":
		index := findDriverSavepoint(s.conn.savepoints, name)
		if index < 0 || s.conn.openTx == nil {
			return nil, fmt.Errorf("no such savepoint: %s", statement.Name)
		}
		committing := index == 0 && s.conn.savepointOwnsTx
		if committing {
			if err := s.conn.validateForeignKeys(ctx, s.conn.openTx); err != nil {
				return nil, err
			}
		}
		if err := s.conn.openTx.Release(name); err != nil {
			return nil, err
		}
		for len(s.conn.savepoints) > index {
			s.conn.savepoints = s.conn.savepoints[:len(s.conn.savepoints)-1]
			s.conn.runtime.PopTransaction()
		}
		s.notifyVtabSavepoint("release", name)
		if committing {
			tx := s.conn.openTx
			before, _ := s.conn.pager.DataVersion(ctx)
			if err := s.conn.finishWriteCommit(ctx, tx, before, "cbs: RELEASE commit failed"); err != nil {
				return nil, err
			}
		}
		return &ExecResult{}, nil
	default:
		return nil, fmt.Errorf("unknown savepoint operation %q", statement.Kind)
	}
}

func findDriverSavepoint(savepoints []string, name string) int {
	for i := len(savepoints) - 1; i >= 0; i-- {
		if strings.EqualFold(savepoints[i], name) {
			return i
		}
	}
	return -1
}

// notifyVtabSavepoint forwards SAVEPOINT / ROLLBACK TO / RELEASE to
// virtual-table modules that implement the Savepointer contract (cache
// invalidation for state the pager has reverted).
func (s *Stmt) notifyVtabSavepoint(kind, name string) {
	for _, tbl := range s.conn.catalog.Tables() {
		if !tbl.Virtual || tbl.VirtualTbl == nil {
			continue
		}
		if sp, ok := tbl.VirtualTbl.(vtab.Savepointer); ok {
			_ = sp.Savepoint(kind, name)
		}
	}
}

// clearTransactionRuntime removes all SQL-visible savepoint frames and the
// outer transaction frame, if one exists. A transaction started by SAVEPOINT
// has no separate outer runtime frame: its first savepoint is the transaction.
func (c *Conn) clearTransactionRuntime() {
	for range c.savepoints {
		c.runtime.PopTransaction()
	}
	if !c.savepointOwnsTx {
		c.runtime.PopTransaction()
	}
	c.savepoints = nil
	c.savepointOwnsTx = false
	// defer_foreign_keys is transaction scoped, unlike foreign_keys.
	c.runtime.SetPragma("defer_foreign_keys", format.Value{Kind: format.ValueInt})
}

func (c *Conn) setOpenTx(tx *pager.Tx) {
	c.openTx = tx
	if c.cbs != nil {
		if tx != nil {
			c.cbs.activeTx.Store(1)
		} else {
			c.cbs.activeTx.Store(0)
		}
	}
}

// finishWriteCommit commits an active write transaction, clears transaction
// state even on commit error, applies any auto-vacuum root-page moves,
// notifies virtual tables, and drains WAL frames for CBS backends.
// Caller must hold c.mu.
func (c *Conn) finishWriteCommit(ctx context.Context, tx *pager.Tx, before int64, errPrefix string) error {
	if err := tx.Commit(ctx); err != nil {
		c.setOpenTx(nil)
		c.clearTransactionRuntime()
		_ = c.notifyVtabTransaction("rollback")
		_ = c.reloadCatalog(ctx, c.pager, true)
		return fmt.Errorf("%s: %w", errPrefix, err)
	}
	c.recordOwnCommit(ctx, before)
	c.pristine = false
	moved := tx.MovedRoots()
	c.setOpenTx(nil)
	c.clearTransactionRuntime()
	// Auto-vacuum may have relocated root pages; rewrite the affected
	// sqlite_schema.rootpage values and reload the catalog so the
	// in-memory roots stay in sync.
	if len(moved) > 0 {
		if err := exec.FixRootPageMoves(ctx, c.wpager, pager.PageNo(1), c.hdr.PageSize, uint32(c.hdr.ReservedPerPage), moved); err != nil {
			return err
		}
		_ = c.reloadCatalog(ctx, c.pager, true)
	}
	if err := c.notifyVtabTransaction("commit"); err != nil {
		return err
	}
	if c.cbs != nil && c.cbs.autoUpload {
		if err := c.drainWALToCBS(ctx); err != nil {
			return err
		}
	} else if c.cbs == nil {
		c.maybeAutoCheckpointLocalWAL(ctx)
	}
	return nil
}

// rollbackOpenTx rolls back the active transaction (if any), restores the
// in-memory catalog on write transactions, and notifies virtual tables.
// Caller must hold c.mu.
func (c *Conn) rollbackOpenTx(ctx context.Context) error {
	if c.openTx == nil {
		return errors.New("cbs: no transaction to rollback")
	}
	wasWrite := c.wpager != nil && c.openTx.IsWrite()
	if c.wpager != nil {
		_ = c.openTx.Rollback()
	}
	c.setOpenTx(nil)
	c.clearTransactionRuntime()
	vtabErr := c.notifyVtabTransaction("rollback")
	if wasWrite {
		_ = c.reloadCatalog(ctx, c.pager, true)
	} else if c.wpager == nil {
		c.releaseDaemonReadLockLocked()
	}
	return vtabErr
}

// execBegin starts an explicit transaction.
func (s *Stmt) execBegin(ctx context.Context) (driver.Result, error) {
	s.conn.mu.Lock()
	defer s.conn.mu.Unlock()
	if s.conn.wpager == nil {
		return nil, errors.New("cbs: cannot BEGIN on read-only connection")
	}
	if queryOnly, _ := s.conn.runtime.Pragma("query_only"); queryOnly.Int != 0 {
		return nil, errs.New(errs.ReadOnly, "attempt to write a readonly database")
	}
	if s.conn.openTx != nil {
		return nil, errors.New("cbs: transaction already open")
	}
	tx, err := s.conn.wpager.Begin(ctx, pager.TxWrite)
	if err != nil {
		return nil, err
	}
	s.conn.setOpenTx(tx)
	s.conn.runtime.PushTransaction("transaction")
	if err := s.conn.notifyVtabTransaction("begin"); err != nil {
		_ = tx.Rollback()
		s.conn.setOpenTx(nil)
		s.conn.clearTransactionRuntime()
		return nil, err
	}
	return &ExecResult{}, nil
}

// execCommit commits an explicit transaction.
func (c *Conn) commitReadOnlyTx(ctx context.Context, tx *pager.Tx) error {
	var commitErr error
	if c.wpager != nil {
		commitErr = tx.Commit(ctx)
	} else {
		c.releaseDaemonReadLockLocked()
	}
	c.setOpenTx(nil)
	c.clearTransactionRuntime()
	if commitErr != nil {
		return fmt.Errorf("cbs: COMMIT read-only: %w", commitErr)
	}
	return nil
}

func (s *Stmt) execCommit(ctx context.Context) (driver.Result, error) {
	s.conn.mu.Lock()
	defer s.conn.mu.Unlock()
	tx := s.conn.openTx
	if tx == nil {
		return nil, errors.New("cbs: no transaction to commit")
	}
	if s.conn.wpager == nil || !tx.IsWrite() {
		if err := s.conn.commitReadOnlyTx(ctx, tx); err != nil {
			return nil, err
		}
		return &ExecResult{}, nil
	}
	if err := s.conn.validateForeignKeys(ctx, tx); err != nil {
		return nil, err
	}
	before, _ := s.conn.pager.DataVersion(ctx)
	if err := s.conn.finishWriteCommit(ctx, tx, before, "cbs: COMMIT failed"); err != nil {
		return nil, err
	}
	return &ExecResult{}, nil
}

// execRollback rolls back an explicit transaction.
func (s *Stmt) execRollback(ctx context.Context) (driver.Result, error) {
	s.conn.mu.Lock()
	defer s.conn.mu.Unlock()
	if err := s.conn.rollbackOpenTx(ctx); err != nil {
		return nil, err
	}
	return &ExecResult{}, nil
}

// notifyVtabTransaction forwards explicit transaction boundaries to
// virtual-table modules that implement the Transactioner contract.
func (c *Conn) notifyVtabTransaction(phase string) error {
	if c.catalog == nil {
		return nil
	}
	for _, tbl := range c.catalog.Tables() {
		if !tbl.Virtual || tbl.VirtualTbl == nil {
			continue
		}
		tr, ok := tbl.VirtualTbl.(vtab.Transactioner)
		if !ok {
			continue
		}
		switch phase {
		case "begin":
			if err := tr.Begin(); err != nil {
				return err
			}
		case "commit":
			if err := tr.Commit(); err != nil {
				return err
			}
		case "rollback":
			if err := tr.Rollback(); err != nil {
				return err
			}
		}
	}
	return nil
}
