package postpass

import "strings"

// The queries return a projected tags object instead of the full postpass tags
// column: only the keys the source classification (osmrepo.ClassifyWay,
// ClassifyRelation, ClassifyZone) and the shared projection helpers read are
// fetched, so every response payload is smaller and the endpoint does not
// serialize tags the generator never uses. The key lists below are the single
// definition of that projection; add a key here when the classifier or a
// projection helper starts reading it.

// addressTagKeys is the tag key list of iterAddressNodes: the classification
// requires building, addr:housenumber and addr:street; the projection reads
// the names and the address parts.
func (r *Repository) addressTagKeys() []string {
	keys := []string{"building", "name"}
	keys = appendLocaleVariant(keys, "name", r.locale)
	keys = append(keys, "addr:housenumber", "addr:street")
	keys = appendLocaleVariant(keys, "addr:street", r.locale)
	keys = append(keys, "addr:city")
	keys = appendLocaleVariant(keys, "addr:city", r.locale)
	return keys
}

// wayTagKeys is the tag key list of the line and polygon way queries: the
// classification reads building and highway, the road projection reads oneway,
// junction and ref, and both projections read the names and address parts.
func (r *Repository) wayTagKeys() []string {
	keys := []string{"building", "addr:housenumber", "addr:street"}
	keys = appendLocaleVariant(keys, "addr:street", r.locale)
	keys = append(keys, "name")
	keys = appendLocaleVariant(keys, "name", r.locale)
	keys = append(keys, "addr:city")
	keys = appendLocaleVariant(keys, "addr:city", r.locale)
	keys = append(keys, "highway", "oneway", "junction", "ref")
	return keys
}

// relationTagKeys is the tag key list of the geometry relation query:
// ClassifyRelation reads landuse and boundary (type is restored by the source,
// Postpass strips it into a flex variable), and the building and area
// projections read the names and address parts.
func (r *Repository) relationTagKeys() []string {
	keys := []string{"building", "landuse", "boundary", "name"}
	keys = appendLocaleVariant(keys, "name", r.locale)
	keys = append(keys, "addr:housenumber", "addr:street")
	keys = appendLocaleVariant(keys, "addr:street", r.locale)
	keys = append(keys, "addr:city")
	keys = appendLocaleVariant(keys, "addr:city", r.locale)
	return keys
}

// zoneTagKeys is the tag key list of the zone query: ClassifyZone reads
// admin_level and place (type is restored like the geometry stream), and the
// zone output reads the names.
func (r *Repository) zoneTagKeys() []string {
	keys := []string{"admin_level", "place", "name"}
	keys = appendLocaleVariant(keys, "name", r.locale)
	return keys
}

// translationTagKeys is the tag key list of the translation query. The
// name:<locale> pair is already required by the query filter; selecting it
// keeps LocalizedPair working on the projected row.
func (r *Repository) translationTagKeys() []string {
	keys := []string{"type", "name"}
	keys = appendLocaleVariant(keys, "name", r.locale)
	return keys
}

// appendLocaleVariant appends key:<locale> when a locale is configured. The
// empty locale keeps the projection to official names, matching the generator
// and LocalizedNamesFromTags.
func appendLocaleVariant(keys []string, key, locale string) []string {
	if locale == "" {
		return keys
	}
	return append(keys, key+":"+locale)
}

// tagProjection renders the SELECT expression that returns only keys of src.
// jsonb_build_object includes a JSON null for every key absent from src and
// jsonb_strip_nulls drops it again, so an omitted tag stays omitted instead of
// becoming an empty tag. Values keep their stored JSON type; decodeTags then
// renders scalars exactly as it rendered the full tags column.
//
// src and keys are build-time literals (table aliases and the fixed lists
// above); the locale appended to a key is validated by New, so neither can
// break out of the SQL literal.
func tagProjection(src string, keys []string) string {
	var b strings.Builder
	b.WriteString("jsonb_strip_nulls(jsonb_build_object(")
	for i, key := range keys {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString("'")
		b.WriteString(key)
		b.WriteString("', ")
		b.WriteString(src)
		b.WriteString("->'")
		b.WriteString(key)
		b.WriteString("'")
	}
	b.WriteString(")) AS tags")
	return b.String()
}
