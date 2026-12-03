// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package storage

import (
	"slices"
	"testing"
)

// newSearchFilterTestStorage seeds the fixed two-user article set used to
// verify restricted search expressions (EntryTitle/EntryTag) combined with
// the legacy full-text keyword path.
//
// Alice (user 1) owns:
//   - 101: title hits "FPGA" only (title contains FPGA, body does not)
//   - 102: tag-only hit (tag FPGA; title and body do not contain FPGA)
//   - 103: body-only hit (FPGA appears only in content)
//   - 104: both title and tag hits
//   - 105: unrelated article
//   - 106..110: extra tag matches used for pagination stability
//
// Bob (user 2) owns articles that must never leak into Alice's results and
// vice versa.
func newSearchFilterTestStorage(t *testing.T) *Storage {
	t.Helper()

	db := openTestDatabase(t)
	db.SetMaxOpenConns(1)

	_, err := db.Exec(`
		SET TIME ZONE 'UTC';
		CREATE TEMP TABLE users (LIKE users INCLUDING DEFAULTS);
		CREATE TEMP TABLE categories (LIKE categories INCLUDING DEFAULTS);
		CREATE TEMP TABLE feeds (LIKE feeds INCLUDING DEFAULTS);
		CREATE TEMP TABLE entries (LIKE entries INCLUDING DEFAULTS);
		CREATE TEMP TABLE feed_icons (LIKE feed_icons INCLUDING DEFAULTS);
		CREATE TEMP TABLE icons (LIKE icons INCLUDING DEFAULTS);

		INSERT INTO users (id, username) VALUES (1, 'fpga-alice'), (2, 'fpga-bob');
		INSERT INTO categories (id, user_id, title, hide_globally) VALUES
			(10, 1, 'Alice category', false),
			(20, 2, 'Bob category', false);
		INSERT INTO feeds (id, user_id, category_id, title, feed_url, site_url, hide_globally) VALUES
			(11, 1, 10, 'Alice feed', 'https://example.org/alice', 'https://example.org/alice', false),
			(21, 2, 20, 'Bob feed', 'https://example.org/bob', 'https://example.org/bob', false);

		INSERT INTO entries
			(id, user_id, feed_id, hash, title, url, author, content, status, starred,
			 published_at, created_at, changed_at, document_vectors, tags)
		VALUES
			(101, 1, 11, 'a101', 'FPGA 开发板入门', 'https://example.org/a/101', 'Alice',
			 'This guide explains board bring-up without any keyword in the body.', 'unread', false,
			 '2025-03-01', '2025-03-01', '2025-03-01', to_tsvector('english', 'FPGA 开发板入门 ' || 'This guide explains board bring-up without any keyword in the body.'),
			 ARRAY['tutorial', 'hardware']),
			(102, 1, 11, 'a102', '周末徒步记', 'https://example.org/a/102', 'Alice',
			 'The mountains were quiet and the weather was fine.', 'unread', false,
			 '2025-03-02', '2025-03-02', '2025-03-02', to_tsvector('english', '周末徒步记 ' || 'The mountains were quiet and the weather was fine.'),
			 ARRAY['FPGA', 'lifestyle']),
			(103, 1, 11, 'a103', '行业观察周报', 'https://example.org/a/103', 'Alice',
			 'Supply chain notes mention FPGA delivery times extending this quarter.', 'read', false,
			 '2025-03-03', '2025-03-03', '2025-03-03', to_tsvector('english', '行业观察周报 ' || 'Supply chain notes mention FPGA delivery times extending this quarter.'),
			 ARRAY['industry']),
			(104, 1, 11, 'a104', 'FPGA 与标签双重命中', 'https://example.org/a/104', 'Alice',
			 'A title and tag article about programmable logic.', 'unread', true,
			 '2025-03-04', '2025-03-04', '2025-03-04', to_tsvector('english', 'FPGA 与标签双重命中 ' || 'A title and tag article about programmable logic.'),
			 ARRAY['FPGA', 'logic']),
			(105, 1, 11, 'a105', '量子计算札记', 'https://example.org/a/105', 'Alice',
			 'Qubit coherence improved in the latest experiment.', 'read', false,
			 '2025-03-05', '2025-03-05', '2025-03-05', to_tsvector('english', '量子计算札记 ' || 'Qubit coherence improved in the latest experiment.'),
			 ARRAY['quantum']),
			(106, 1, 11, 'a106', 'Tag pagination 106', 'https://example.org/a/106', 'Alice',
			 'Pagination fixture one.', 'unread', false,
			 '2025-03-06', '2025-03-06', '2025-03-06', to_tsvector('english', 'Tag pagination 106 ' || 'Pagination fixture one.'),
			 ARRAY['FPGA']),
			(107, 1, 11, 'a107', 'Tag pagination 107', 'https://example.org/a/107', 'Alice',
			 'Pagination fixture two.', 'unread', false,
			 '2025-03-07', '2025-03-07', '2025-03-07', to_tsvector('english', 'Tag pagination 107 ' || 'Pagination fixture two.'),
			 ARRAY['FPGA']),
			(108, 1, 11, 'a108', 'Tag pagination 108', 'https://example.org/a/108', 'Alice',
			 'Pagination fixture three.', 'unread', false,
			 '2025-03-08', '2025-03-08', '2025-03-08', to_tsvector('english', 'Tag pagination 108 ' || 'Pagination fixture three.'),
			 ARRAY['FPGA']),
			(109, 1, 11, 'a109', 'Tag pagination 109', 'https://example.org/a/109', 'Alice',
			 'Pagination fixture four.', 'unread', false,
			 '2025-03-09', '2025-03-09', '2025-03-09', to_tsvector('english', 'Tag pagination 109 ' || 'Pagination fixture four.'),
			 ARRAY['FPGA']),
			(110, 1, 11, 'a110', 'Tag pagination 110', 'https://example.org/a/110', 'Alice',
			 'Pagination fixture five.', 'unread', false,
			 '2025-03-10', '2025-03-10', '2025-03-10', to_tsvector('english', 'Tag pagination 110 ' || 'Pagination fixture five.'),
			 ARRAY['FPGA']),
			(201, 2, 21, 'b201', 'Bob 的 FPGA 项目笔记', 'https://example.org/b/201', 'Bob',
			 'Bob works on an FPGA project too.', 'unread', false,
			 '2025-03-01', '2025-03-01', '2025-03-01', to_tsvector('english', 'Bob 的 FPGA 项目笔记 ' || 'Bob works on an FPGA project too.'),
			 ARRAY['FPGA', 'work']),
			(202, 2, 21, 'b202', 'Bob 的日常', 'https://example.org/b/202', 'Bob',
			 'Bob read an article mentioning FPGA in the body text.', 'read', false,
			 '2025-03-02', '2025-03-02', '2025-03-02', to_tsvector('english', 'Bob 的日常 ' || 'Bob read an article mentioning FPGA in the body text.'),
			 ARRAY['life']),
			(203, 2, 21, 'b203', 'Bob 的园艺', 'https://example.org/b/203', 'Bob',
			 'Tomatoes need regular watering.', 'unread', false,
			 '2025-03-03', '2025-03-03', '2025-03-03', to_tsvector('english', 'Bob 的园艺 ' || 'Tomatoes need regular watering.'),
			 ARRAY['garden']);
	`)
	if err != nil {
		t.Fatal(err)
	}

	return NewStorage(db)
}

func searchFilterIDs(t *testing.T, builder *EntryQueryBuilder) []int64 {
	t.Helper()
	entries, err := builder.GetEntries()
	if err != nil {
		t.Fatalf("GetEntries: %v", err)
	}
	ids := make([]int64, 0, len(entries))
	for _, entry := range entries {
		ids = append(ids, entry.ID)
	}
	// Queries without an explicit ORDER BY do not guarantee row order; the
	// assertions below check result sets. Pagination order is tested separately.
	slices.Sort(ids)
	return ids
}

func TestSearchEntryTitleExpression(t *testing.T) {
	store := newSearchFilterTestStorage(t)

	// Alice: title regex hits the two articles whose titles contain FPGA.
	ids := searchFilterIDs(t, store.NewEntryQueryBuilder(1).WithSearchFieldFilter("EntryTitle", "FPGA"))
	if want := []int64{101, 104}; !slices.Equal(ids, want) {
		t.Fatalf("alice EntryTitle=FPGA = %v, want %v", ids, want)
	}

	// Bob is scoped to his own articles.
	ids = searchFilterIDs(t, store.NewEntryQueryBuilder(2).WithSearchFieldFilter("EntryTitle", "FPGA"))
	if want := []int64{201}; !slices.Equal(ids, want) {
		t.Fatalf("bob EntryTitle=FPGA = %v, want %v", ids, want)
	}
}

func TestSearchEntryTagExpression(t *testing.T) {
	store := newSearchFilterTestStorage(t)

	// Alice: every article carrying the FPGA tag, including the tag-only 102
	// and the pagination fixtures 106..110.
	ids := searchFilterIDs(t, store.NewEntryQueryBuilder(1).WithSearchFieldFilter("EntryTag", "FPGA"))
	if want := []int64{102, 104, 106, 107, 108, 109, 110}; !slices.Equal(ids, want) {
		t.Fatalf("alice EntryTag=FPGA = %v, want %v", ids, want)
	}

	ids = searchFilterIDs(t, store.NewEntryQueryBuilder(2).WithSearchFieldFilter("EntryTag", "FPGA"))
	if want := []int64{201}; !slices.Equal(ids, want) {
		t.Fatalf("bob EntryTag=FPGA = %v, want %v", ids, want)
	}

	// A regex that must not match tags returns nothing rather than the whole set.
	ids = searchFilterIDs(t, store.NewEntryQueryBuilder(1).WithSearchFieldFilter("EntryTag", "ZzzNoSuchTag"))
	if len(ids) != 0 {
		t.Fatalf("expected no tag matches, got %v", ids)
	}
}

func TestSearchPlainKeywordHitsBodyOnlyArticle(t *testing.T) {
	store := newSearchFilterTestStorage(t)

	// Legacy full-text keyword path: FPGA matches title+content vectors but
	// never tags. Alice gets the title hits (101, 104) and the body-only hit
	// (103); the tag-only article 102 is excluded.
	ids := searchFilterIDs(t, store.NewEntryQueryBuilder(1).WithSearchQuery("FPGA"))
	if want := []int64{101, 103, 104}; !slices.Equal(ids, want) {
		t.Fatalf("alice keyword FPGA = %v, want %v", ids, want)
	}

	// Bob's body-only article 202 and title article 201 are both keyword hits.
	ids = searchFilterIDs(t, store.NewEntryQueryBuilder(2).WithSearchQuery("FPGA"))
	if want := []int64{201, 202}; !slices.Equal(ids, want) {
		t.Fatalf("bob keyword FPGA = %v, want %v", ids, want)
	}
}

func TestSearchKeywordCombinedWithTagExpression(t *testing.T) {
	store := newSearchFilterTestStorage(t)

	// AND combination: keyword FPGA (title/content vector) AND tag FPGA.
	// Only 104 satisfies both (102 has the tag but no FPGA in title/body;
	// 101 has FPGA in the title but not the tag).
	ids := searchFilterIDs(t, store.NewEntryQueryBuilder(1).
		WithSearchQuery("FPGA").
		WithSearchFieldFilter("EntryTag", "FPGA"))
	if want := []int64{104}; !slices.Equal(ids, want) {
		t.Fatalf("combined keyword+tag = %v, want %v", ids, want)
	}

	// Keyword combined with a title expression intersects the same way.
	ids = searchFilterIDs(t, store.NewEntryQueryBuilder(1).
		WithSearchQuery("FPGA").
		WithSearchFieldFilter("EntryTitle", "双重命中"))
	if want := []int64{104}; !slices.Equal(ids, want) {
		t.Fatalf("combined keyword+title = %v, want %v", ids, want)
	}
}

func TestSearchFilterCountMatchesList(t *testing.T) {
	store := newSearchFilterTestStorage(t)

	cases := []struct {
		name   string
		userID int64
		build  func(userID int64) *EntryQueryBuilder
		want   int
	}{
		{"title alice", 1, func(u int64) *EntryQueryBuilder {
			return store.NewEntryQueryBuilder(u).WithSearchFieldFilter("EntryTitle", "FPGA")
		}, 2},
		{"tag alice", 1, func(u int64) *EntryQueryBuilder {
			return store.NewEntryQueryBuilder(u).WithSearchFieldFilter("EntryTag", "FPGA")
		}, 7},
		{"keyword alice", 1, func(u int64) *EntryQueryBuilder {
			return store.NewEntryQueryBuilder(u).WithSearchQuery("FPGA")
		}, 3},
		{"combined alice", 1, func(u int64) *EntryQueryBuilder {
			return store.NewEntryQueryBuilder(u).WithSearchQuery("FPGA").WithSearchFieldFilter("EntryTag", "FPGA")
		}, 1},
		{"tag bob", 2, func(u int64) *EntryQueryBuilder {
			return store.NewEntryQueryBuilder(u).WithSearchFieldFilter("EntryTag", "FPGA")
		}, 1},
		{"no match", 1, func(u int64) *EntryQueryBuilder {
			return store.NewEntryQueryBuilder(u).WithSearchFieldFilter("EntryTitle", "does-not-exist")
		}, 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			count, err := tc.build(tc.userID).CountEntries()
			if err != nil {
				t.Fatalf("CountEntries: %v", err)
			}
			entries, total, err := tc.build(tc.userID).GetEntriesWithCount()
			if err != nil {
				t.Fatalf("GetEntriesWithCount: %v", err)
			}
			if count != tc.want {
				t.Errorf("CountEntries = %d, want %d", count, tc.want)
			}
			if total != tc.want {
				t.Errorf("window total = %d, want %d", total, tc.want)
			}
			if len(entries) != tc.want {
				t.Errorf("page entries = %d, want %d", len(entries), tc.want)
			}
		})
	}
}

func TestSearchFilterPaginationStable(t *testing.T) {
	store := newSearchFilterTestStorage(t)

	// Seven Alice entries carry the FPGA tag. Page through with limit 3 and
	// the same id tiebreak the web search handler appends after ranking.
	const pageSize = 3
	seen := make(map[int64]bool)
	var collected []int64
	for offset := 0; ; offset += pageSize {
		builder := store.NewEntryQueryBuilder(1).
			WithSearchFieldFilter("EntryTag", "FPGA").
			WithSorting("id", "DESC").
			WithOffset(offset).
			WithLimit(pageSize)

		entries, total, err := builder.GetEntriesWithCount()
		if err != nil {
			t.Fatalf("page offset=%d: %v", offset, err)
		}
		if total != 7 {
			t.Fatalf("total = %d, want 7", total)
		}
		if len(entries) == 0 {
			break
		}
		for _, entry := range entries {
			if seen[entry.ID] {
				t.Fatalf("duplicate entry %d across pages at offset %d", entry.ID, offset)
			}
			seen[entry.ID] = true
			collected = append(collected, entry.ID)
		}
		if len(entries) < pageSize {
			break
		}
	}

	if len(collected) != 7 {
		t.Fatalf("collected %d unique entries, want 7: %v", len(collected), collected)
	}
	// DESC id order: 110, 109, 108 | 107, 106, 104 | 102
	want := []int64{110, 109, 108, 107, 106, 104, 102}
	if !slices.Equal(collected, want) {
		t.Fatalf("pagination order = %v, want %v", collected, want)
	}
}

func TestSearchFieldFilterRegexSemantics(t *testing.T) {
	store := newSearchFilterTestStorage(t)

	// Regex metacharacters and case-insensitive matching are evaluated by the
	// database against each tag/title value.
	ids := searchFilterIDs(t, store.NewEntryQueryBuilder(1).WithSearchFieldFilter("EntryTag", `^fpga$`))
	// ~* is case-insensitive and unanchored-by-default? No: ^...$ anchors the
	// whole tag value, so only tags exactly equal to FPGA match.
	if want := []int64{102, 104, 106, 107, 108, 109, 110}; !slices.Equal(ids, want) {
		t.Fatalf("anchored tag regex = %v, want %v", ids, want)
	}

	ids = searchFilterIDs(t, store.NewEntryQueryBuilder(1).WithSearchFieldFilter("EntryTitle", `fpga`))
	if want := []int64{101, 104}; !slices.Equal(ids, want) {
		t.Fatalf("case-insensitive title regex = %v, want %v", ids, want)
	}
}
