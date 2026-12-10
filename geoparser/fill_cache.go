package geoparser

import (
	"iter"
	"sync"

	"github.com/paulmach/osm"
	"github.com/royalcat/rgeocache/internal/osmrepo"
	"github.com/royalcat/rgeocache/internal/progress"
	"github.com/sourcegraph/conc/pool"
)

// Generation is deterministic: the output depends only on the input and the
// configuration, never on thread count or scheduling. Workers compute results
// concurrently, but every result goes through a sequencer that releases it in
// input order, and every decision that depends on "who came first" (duplicate
// ids, claim sequence numbers) is taken in the single-threaded loop that reads
// the input.

// sequencerWindow is the number of results one stage may have in flight.
func (f *GeoGen) sequencerWindow() int {
	return max(256, 64*f.config.Threads)
}

// fillRelCache loads the name translations and then the zones before the parse
// pass runs. The translations must be complete first: the zone output localizes
// names through the cache. Translation relations win over zone tags for the
// same official name, as they did when both came from the relation pass.
func (f *GeoGen) fillRelCache(parse *progress.Stage) error {
	counts := f.repo.Counts()
	stage := parse.Counter("relations cache", counts.ZoneRelations+counts.TranslationRelations, progress.Count)
	defer stage.Done()

	for translation, err := range f.repo.IterTranslations() {
		if err != nil {
			return err
		}
		stage.Add(1)
		f.applyTranslation(translation)
	}

	for zone, err := range f.repo.IterZones() {
		if err != nil {
			return err
		}
		stage.Add(1)
		f.cacheZone(zone)
	}

	if f.localizationConflicts > 0 {
		f.log.Warn("Conflicting name localizations, kept the first in relation order",
			"conflicts", f.localizationConflicts)
	}
	return nil
}

// emitter returns a sequencer sink that forwards batches to ch.
func emitter(ch chan<- parseItem) func([]parseItem) {
	return func(items []parseItem) {
		for _, item := range items {
			if !item.empty() {
				ch <- item
			}
		}
	}
}

// objectStreamItem is one item of the merged address-node and way stream.
type objectStreamItem struct {
	node  *osm.Node
	way   osmrepo.Way
	isWay bool
}

// parseDatabase reads address nodes and ways together, then the relations,
// and feeds the two collectors:
//
//   - wayItems receives the ways, then the relations, each in input order;
//   - nodeItems receives the address nodes in input order.
//
// The streams are separate because nodes and ways are read concurrently (see
// below): their interleaving is not deterministic, so they must not share an
// output order. The nodes are appended after everything else (see
// ParseOSMData); they never take part in the road graph, so that is safe.
func (f *GeoGen) parseDatabase(wayItems, nodeItems chan<- parseItem, parse *progress.Stage) error {
	window := f.sequencerWindow()

	nodeSeq := newSequencer(window, emitter(nodeItems))
	waySeq := newSequencer(window, emitter(wayItems))
	workers := pool.New().WithMaxGoroutines(f.config.Threads)

	counts := f.repo.Counts()

	// Address nodes and ways have to be read together: while the node iterator
	// keeps the OSM window cache warm, way-node lookups hit it. Reading nodes
	// first and ways afterwards turns every way-node lookup into a block decode
	// (measured ~14x slower on the post-CIS input).
	stream := mergeNodeWayStreams(f.repo.IterAddressNodes(), f.repo.IterWays())

	nodesAndWays := parse.Group("nodes and ways")
	nodes := nodesAndWays.Counter("nodes", counts.AddressNodes, progress.Count)
	ways := nodesAndWays.Counter("ways", counts.RoadWays+counts.BuildingWays, progress.Count)
	finishNodesAndWays := func() {
		nodes.Done()
		ways.Done()
		nodesAndWays.Done()
	}
	defer finishNodesAndWays()

	// The claim sequence number picks which way's attributes win at a shared
	// node. It is assigned here, in the single-threaded loop, to the ways that
	// survive the duplicate check, so it follows the way input order.
	var claimSeq uint32
	var parseErr error
	for item, err := range stream {
		if err != nil {
			parseErr = err
			break
		}
		if item.isWay {
			ways.Add(1)
			f.seenWays.Add(1)
			if item.way.Object == nil {
				continue
			}
			if !f.parsedWays.Add(int64(item.way.Object.ID)) {
				f.parsedWaysDupes.Add(1)
				continue
			}
			claimSeq++
			claim := claimSeq
			waySeq.submit(workers, func() []parseItem { return itemsOf(f.parseWay(item.way, claim)) })
			continue
		}

		nodes.Add(1)
		f.seenNodes.Add(1)
		if item.node == nil || !osmrepo.IsAddressBuilding(item.node.Tags) {
			continue
		}
		nodeSeq.submit(workers, func() []parseItem {
			point, ok := f.parseNode(item.node)
			if !ok {
				return nil
			}
			return []parseItem{{Points: []geoPoint{point}}}
		})
	}

	// Barrier: relation parsing consults the set of parsed ways, which must be
	// final (and every way batch emitted) before the first relation starts.
	workers.Wait()
	finishNodesAndWays()
	if parseErr != nil {
		return parseErr
	}

	// Relations are a separate pass. Running three sources concurrently made
	// the OSM window cache drop relation windows under collector backpressure;
	// the relation set is small enough that a dedicated pass costs little.
	relSeq := newSequencer(window, emitter(wayItems))
	workers = pool.New().WithMaxGoroutines(f.config.Threads)
	relations := parse.Counter("relations", relationCount(counts), progress.Count)
	defer relations.Done()
	for rel, err := range iterWithProgress(f.repo.IterRelations(), relations) {
		if err != nil {
			parseErr = err
			break
		}
		f.seenRelations.Add(1)
		if rel.Object == nil {
			continue
		}
		if !f.parsedRelations.Add(int64(rel.Object.ID)) {
			f.parsedRelationsDupes.Add(1)
			continue
		}
		// Zones are consumed by fillRelCache; the relation pass only produces
		// points for areas and buildings. Name translations are a separate
		// stream and never reach this pass. Area wins over building in
		// parseRelation.
		if !rel.Kinds.Has(osmrepo.RelationArea) &&
			!rel.Kinds.Has(osmrepo.RelationBuilding) {
			continue
		}
		relSeq.submit(workers, func() []parseItem { return f.parseRelation(rel) })
	}

	workers.Wait()
	if parseErr != nil {
		return parseErr
	}

	if stats := f.repo.Stats(); stats != (osmrepo.CoordCacheStats{}) {
		f.log.Info("Node coordinate cache",
			"hits", stats.Hits, "probation_hits", stats.ProbationHits, "misses", stats.Misses,
			"ghost_admits", stats.GhostAdmits, "evictions", stats.Evictions,
			"entries", stats.Entries, "bytes", stats.Bytes)
	}

	f.log.Info("Seen nodes", "seen", f.seenNodes.Load(), "index", counts.AddressNodes)
	f.log.Info("Seen ways", "seen", f.seenWays.Load(), "index", counts.RoadWays+counts.BuildingWays)
	f.log.Info("Seen relations", "seen", f.seenRelations.Load(), "index", relationCount(counts))
	f.log.Info("Duplicate way parse", "duplicates", f.parsedWaysDupes.Load())
	f.log.Info("Duplicate relation parse", "duplicates", f.parsedRelationsDupes.Load())

	return nil
}

// relationCount is the total number of classified geometry relations a
// repository may yield to the parse pass; a relation with several kinds is
// counted once per kind, so this is an overestimate used for progress output.
// Translation relations are absent from IterRelations and are counted by the
// fill-cache stage instead.
func relationCount(counts osmrepo.Counts) int64 {
	return counts.ZoneRelations + counts.BuildingRelations + counts.AreaRelations
}

// mergeNodeWayStreams reads address nodes and ways concurrently and yields
// whichever object arrives first. The interleaving is not deterministic, which
// is fine: nodes and ways are dispatched to separate ordered sequencers.
func mergeNodeWayStreams(nodes iter.Seq2[*osm.Node, error], ways iter.Seq2[osmrepo.Way, error]) iter.Seq2[objectStreamItem, error] {
	type elem struct {
		item objectStreamItem
		err  error
	}

	out := make(chan elem, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for node, err := range nodes {
			out <- elem{item: objectStreamItem{node: node}, err: err}
		}
	}()
	go func() {
		defer wg.Done()
		for way, err := range ways {
			out <- elem{item: objectStreamItem{way: way, isWay: true}, err: err}
		}
	}()
	go func() {
		wg.Wait()
		close(out)
	}()

	return func(yield func(objectStreamItem, error) bool) {
		for val := range out {
			if !yield(val.item, val.err) {
				return
			}
		}
	}
}

func iterWithProgress[T any](source iter.Seq2[T, error], stage *progress.Stage) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		for item, err := range source {
			if !yield(item, err) {
				return
			}
			stage.Add(1)
		}
	}
}
