package postpass

import (
	"slices"
	"strings"
	"testing"
)

// TestTagKeyLists pins the exact tag projection of every stream. The lists are
// the definition of what Postpass returns; adding a tag the classifier or a
// projection helper reads means adding it here.
func TestTagKeyLists(t *testing.T) {
	repo := newTestRepository(t, "http://127.0.0.1:1", func(c *Config) { c.Locale = "ru" })
	plain := newTestRepository(t, "http://127.0.0.1:1", nil)

	cases := []struct {
		name  string
		got   []string
		want  []string
		plain []string
	}{
		{
			name: "address nodes",
			got:  repo.addressTagKeys(),
			want: []string{
				"building", "name", "name:ru",
				"addr:housenumber", "addr:street", "addr:street:ru",
				"addr:city", "addr:city:ru",
			},
			plain: []string{
				"building", "name",
				"addr:housenumber", "addr:street",
				"addr:city",
			},
		},
		{
			name: "ways",
			got:  repo.wayTagKeys(),
			want: []string{
				"building", "addr:housenumber", "addr:street", "addr:street:ru",
				"name", "name:ru", "addr:city", "addr:city:ru",
				"highway", "oneway", "junction", "ref",
			},
			plain: []string{
				"building", "addr:housenumber", "addr:street",
				"name", "addr:city",
				"highway", "oneway", "junction", "ref",
			},
		},
		{
			name: "geometry relations",
			got:  repo.relationTagKeys(),
			want: []string{
				"building", "landuse", "boundary", "name", "name:ru",
				"addr:housenumber", "addr:street", "addr:street:ru",
				"addr:city", "addr:city:ru",
			},
			plain: []string{
				"building", "landuse", "boundary", "name",
				"addr:housenumber", "addr:street", "addr:city",
			},
		},
		{
			name:  "zones",
			got:   repo.zoneTagKeys(),
			want:  []string{"admin_level", "place", "name", "name:ru"},
			plain: []string{"admin_level", "place", "name"},
		},
		{
			name:  "translations",
			got:   repo.translationTagKeys(),
			want:  []string{"type", "name", "name:ru"},
			plain: []string{"type", "name"},
		},
	}

	for _, tc := range cases {
		if !slices.Equal(tc.got, tc.want) {
			t.Errorf("%s locale keys = %v, want %v", tc.name, tc.got, tc.want)
		}
	}

	plainLists := [][]string{
		plain.addressTagKeys(),
		plain.wayTagKeys(),
		plain.relationTagKeys(),
		plain.zoneTagKeys(),
		plain.translationTagKeys(),
	}
	for i, want := range [][]string{
		cases[0].plain, cases[1].plain, cases[2].plain, cases[3].plain, cases[4].plain,
	} {
		if !slices.Equal(plainLists[i], want) {
			t.Errorf("%s empty-locale keys = %v, want %v", cases[i].name, plainLists[i], want)
		}
	}
}

func TestTagProjectionExpression(t *testing.T) {
	got := tagProjection("w.tags", []string{"building", "name:ru"})
	want := "jsonb_strip_nulls(jsonb_build_object('building', w.tags->'building', 'name:ru', w.tags->'name:ru')) AS tags"
	if got != want {
		t.Fatalf("tagProjection = %q, want %q", got, want)
	}
}

// TestQueriesUseTagProjection checks that every stream selects only the
// projected keys and no longer returns the full tags column. It also checks
// that an empty locale selects no localized key.
func TestQueriesUseTagProjection(t *testing.T) {
	ru := newTestRepository(t, "http://127.0.0.1:1", func(c *Config) { c.Locale = "ru" })
	plain := newTestRepository(t, "http://127.0.0.1:1", nil)

	type queryCase struct {
		name  string
		ru    string
		plain string
		src   string
		keys  []string
	}

	cases := []queryCase{
		{
			name: "address nodes",
			ru:   ru.nodesSQL(0), plain: plain.nodesSQL(0),
			src: "tags",
			keys: []string{
				"building", "name", "name:ru",
				"addr:housenumber", "addr:street", "addr:street:ru",
				"addr:city", "addr:city:ru",
			},
		},
		{
			name: "line ways",
			ru:   ru.lineWaysSQL(0), plain: plain.lineWaysSQL(0),
			src: "w.tags",
			keys: []string{
				"building", "addr:housenumber", "addr:street", "addr:street:ru",
				"name", "name:ru", "addr:city", "addr:city:ru",
				"highway", "oneway", "junction", "ref",
			},
		},
		{
			name: "polygon ways",
			ru:   ru.polygonWaysSQL(0), plain: plain.polygonWaysSQL(0),
			src: "w.tags",
			keys: []string{
				"building", "addr:housenumber", "addr:street", "addr:street:ru",
				"name", "name:ru", "addr:city", "addr:city:ru",
				"highway", "oneway", "junction", "ref",
			},
		},
		{
			name: "geometry relations",
			ru:   ru.relationGeometrySQL(0), plain: plain.relationGeometrySQL(0),
			src: "p.tags",
			keys: []string{
				"building", "landuse", "boundary", "name", "name:ru",
				"addr:housenumber", "addr:street", "addr:street:ru",
				"addr:city", "addr:city:ru",
			},
		},
		{
			name: "zones",
			ru:   ru.zoneGeometrySQL(0), plain: plain.zoneGeometrySQL(0),
			src:  "p.tags",
			keys: []string{"admin_level", "place", "name", "name:ru"},
		},
		{
			name: "translations",
			ru:   ru.relationLocalizationSQL(0), plain: plain.relationLocalizationSQL(0),
			src:  "tags",
			keys: []string{"type", "name", "name:ru"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, localeQuery := range []struct {
				name  string
				sql   string
				local bool
			}{
				{name: "locale", sql: tc.ru, local: true},
				{name: "empty locale", sql: tc.plain, local: false},
			} {
				sql := localeQuery.sql
				if !strings.Contains(sql, "jsonb_strip_nulls(jsonb_build_object(") {
					t.Errorf("%s query has no projected tags object:\n%s", localeQuery.name, sql)
				}
				for _, key := range tc.keys {
					if !localeQuery.local && strings.Contains(key, ":ru") {
						continue
					}
					pair := "'" + key + "', " + tc.src + "->'" + key + "'"
					if !strings.Contains(sql, pair) {
						t.Errorf("%s query missing projected key %q:\n%s", localeQuery.name, key, sql)
					}
				}
				if !localeQuery.local {
					if strings.Contains(sql, ":ru") {
						t.Errorf("empty-locale query still selects a localized key:\n%s", sql)
					}
				}
			}

			// The whole tag column must no longer be selected.
			if strings.Contains(tc.ru, "       "+tc.src+" AS tags\n") ||
				strings.Contains(tc.ru, "SELECT id, tags\n") {
				t.Errorf("query still selects the full tags column:\n%s", tc.ru)
			}
			// Projecting tags must not change pagination or geometry handling.
			if !strings.Contains(tc.ru, "ORDER BY ") || !strings.Contains(tc.ru, "LIMIT ") {
				t.Errorf("query lost its order or page limit:\n%s", tc.ru)
			}
		})
	}

	// Counts are aggregate queries over the same tags; they are deliberately
	// not projected.
	counts := ru.countsSQLFor(ru.bbox, true)
	if strings.Contains(counts, "jsonb_strip_nulls") {
		t.Errorf("count query projects tags:\n%s", counts)
	}
}

// TestTagProjectionKeepsGeometrySQL pins the parts of the geometry queries that
// tag projection must not touch: the exact bbox filter, the area clipping CASE
// and the keyset pagination.
func TestTagProjectionKeepsGeometrySQL(t *testing.T) {
	repo := newTestRepository(t, "http://127.0.0.1:1", func(c *Config) { c.Locale = "ru" })

	geometry := repo.relationGeometrySQL(7)
	for _, want := range []string{
		"CASE WHEN p.tags->>'landuse' IN ('quarry','industrial')",
		"THEN ST_CollectionExtract(ST_Intersection(p.geom, ST_MakeEnvelope(-10,-5,10,5,4326)), 3)",
		"ELSE p.geom",
		"ST_Intersects(p.geom, ST_MakeEnvelope(-10,-5,10,5,4326))",
		"p.osm_id > 7",
		"ORDER BY p.osm_id",
		"LIMIT 1000",
	} {
		if !strings.Contains(geometry, want) {
			t.Errorf("geometry query missing %q:\n%s", want, geometry)
		}
	}

	zone := repo.zoneGeometrySQL(0)
	for _, want := range []string{
		"ST_AsBinary(p.geom)",
		"p.tags->>'admin_level' IN ('2','4')",
		"p.tags->>'place' IN ('city','town','village','hamlet','isolated_dwelling','farm')",
		"ORDER BY p.osm_id",
	} {
		if !strings.Contains(zone, want) {
			t.Errorf("zone query missing %q:\n%s", want, zone)
		}
	}
	// Zones keep their full geometry: clipping them would break the border
	// trees for a zone that contains the bbox.
	if strings.Contains(zone, "ST_Intersection") {
		t.Errorf("zone query clips the geometry:\n%s", zone)
	}
}
