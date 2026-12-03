package web

import (
	"errors"
	"io/fs"
	"os"
)

type streamJournals struct {
	claims, workflows journalFile
}

func (a streamJournals) matches(b streamJournals) bool {
	return a.claims.matches(b.claims) && a.workflows.matches(b.workflows)
}

type journalFile struct {
	info fs.FileInfo
	err  error
}

func (s Server) streamJournals() streamJournals {
	var journals streamJournals
	// Claim writes replace files atomically, changing the directory metadata.
	if s.IssueClaims != nil && s.IssueClaims.Root != "" {
		journals.claims.info, journals.claims.err = os.Stat(s.IssueClaims.Root)
	}
	if s.Workflows != nil && s.Workflows.StatePath != "" {
		journals.workflows.info, journals.workflows.err = os.Stat(s.Workflows.StatePath)
	}
	return journals
}

func (a journalFile) matches(b journalFile) bool {
	if a.info == nil || b.info == nil {
		isMissing := func(f journalFile) bool { return f.err == nil || errors.Is(f.err, fs.ErrNotExist) }
		return a.info == nil && b.info == nil && isMissing(a) && isMissing(b)
	}
	return os.SameFile(a.info, b.info) && a.info.ModTime().Equal(b.info.ModTime()) && a.info.Size() == b.info.Size()
}
