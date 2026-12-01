package db

import (
	"context"
	"errors"
	"testing"
)

// A root's life in the index: added, files written in one transaction, changed, removed,
// and the drive found missing.
func TestRootFilesAndTitles(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	root, err := s.AddRoot(ctx, "/drive/Movies", Movies)
	must(t, err)

	var heat, sintel int64
	must(t, s.Tx(ctx, func(tx *Tx) error {
		var err error
		if heat, err = tx.FindOrCreateTitle(ctx, Movies, "heat", 1995, "Heat"); err != nil {
			return err
		}
		if sintel, err = tx.FindOrCreateTitle(ctx, Movies, "sintel", 2010, "Sintel"); err != nil {
			return err
		}
		for _, f := range []File{
			{RootID: root.ID, Path: "/drive/Movies/Heat.mkv", Size: 10, MTime: 1, TitleID: heat},
			{RootID: root.ID, Path: "/drive/Movies/Sintel.mkv", Size: 20, MTime: 2, TitleID: sintel},
		} {
			if _, err := tx.InsertFile(ctx, f); err != nil {
				return err
			}
		}
		return nil
	}))

	f, err := s.FileByPath(ctx, "/drive/Movies/Heat.mkv")
	must(t, err)
	if f.TitleID != heat || f.Kind != "file" {
		t.Fatalf("file by path: %+v", f)
	}
	must(t, s.Tx(ctx, func(tx *Tx) error { return tx.UpdateFileStat(ctx, f.ID, 11, 3) }))
	stats, err := s.FileStats(ctx, root.ID)
	must(t, err)
	if st := stats["/drive/Movies/Heat.mkv"]; st.Size != 11 || st.MTime != 3 {
		t.Fatalf("updated stat: %+v", st)
	}

	must(t, s.SetTitleStatus(ctx, sintel, StatusUnmatched))
	unmatched, err := s.ListTitles(ctx, TitleFilter{Statuses: []MatchStatus{StatusUnmatched}})
	must(t, err)
	if len(unmatched) != 1 || unmatched[0].ID != sintel {
		t.Fatalf("unmatched titles: %+v", unmatched)
	}
	counts, err := s.CountByCategory(ctx)
	must(t, err)
	if counts[Movies] != 2 {
		t.Fatalf("counts: %v", counts)
	}

	// The file goes, and its title with it.
	must(t, s.Tx(ctx, func(tx *Tx) error {
		if err := tx.DeleteFile(ctx, f.ID); err != nil {
			return err
		}
		_, err := tx.DeleteOrphanTitles(ctx)
		return err
	}))
	if _, err := s.Title(ctx, heat); !errors.Is(err, ErrNotFound) {
		t.Fatalf("orphan title kept: %v", err)
	}
	if _, err := s.FileByPath(ctx, "/drive/Movies/Heat.mkv"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted file found: %v", err)
	}

	// The drive wasn't mounted at the last scan: the root says so, its index stays.
	must(t, s.MarkRootScanned(ctx, root.ID, false))
	roots, err := s.Roots(ctx)
	must(t, err)
	if len(roots) != 1 || roots[0].Available || roots[0].LastScan == 0 {
		t.Fatalf("roots after a missing drive: %+v", roots)
	}
}

func TestEpisodesReplacedBySeason(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	root, err := s.AddRoot(ctx, "/drive/TV", TVShows)
	must(t, err)
	var show int64
	must(t, s.Tx(ctx, func(tx *Tx) error {
		var err error
		show, err = tx.FindOrCreateTitle(ctx, TVShows, "friends", 0, "Friends")
		if err != nil {
			return err
		}
		_, err = tx.InsertFile(ctx, File{RootID: root.ID, Path: "/drive/TV/Friends.S01E01.mkv", TitleID: show, Season: 1, Episode: 1})
		return err
	}))
	must(t, s.ReplaceSeason(ctx, show, 1, []Episode{{Season: 1, Episode: 1, Name: "Pilot"}, {Season: 1, Episode: 2, Name: "Two"}}))
	must(t, s.ReplaceSeason(ctx, show, 1, []Episode{{Season: 1, Episode: 1, Name: "The One Where It All Began"}}))
	eps, err := s.Episodes(ctx, show)
	must(t, err)
	if len(eps) != 1 || eps[0].Name != "The One Where It All Began" {
		t.Fatalf("a season's episodes are replaced, not added to: %+v", eps)
	}
}

func TestStreamedEpisode(t *testing.T) {
	ctx := context.Background()
	s := openTest(t)
	if _, err := s.StreamedEpisode(ctx, 7); !errors.Is(err, ErrNotFound) {
		t.Fatalf("nothing streamed yet: %v", err)
	}
	must(t, s.SetStreamedEpisode(ctx, StreamedEpisode{TMDBID: 7, Season: 1, Episode: 1}))
	must(t, s.SetStreamedEpisode(ctx, StreamedEpisode{TMDBID: 7, Season: 1, Episode: 2, Finished: true}))
	got, err := s.StreamedEpisode(ctx, 7)
	must(t, err)
	if got != (StreamedEpisode{TMDBID: 7, Season: 1, Episode: 2, Finished: true}) {
		t.Fatalf("last streamed: %+v", got)
	}
}
