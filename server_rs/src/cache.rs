//! V2 cache file loader (mmap-only).
//!
//! The v2 cache format:
//!
//! ```text
//! [0..4)   Magic "RGEO"
//! [4..8)   Compat level u32 LE (must be 2)
//! [8..12)  V2Header protobuf size u32 LE
//! [12..H)  V2Header protobuf
//! [H..)    CacheMetadata protobuf (metadata_size bytes)
//! ...      String offset index (strings_index_size bytes, N × u32 LE)
//! ...      String data block (strings_data_size bytes, null-terminated)
//! ...      V2ZonesSection protobuf (zones_size bytes)
//! ...      KDBH binary block (32-byte header + tree + data)
//! ```
//!
//! KDBH binary block (after the 32-byte header):
//!
//! ```text
//! Tree section (N = num_points):
//!   [H      .. H+N*8)   idxs     N × i64 LE   (sorted original indices)
//!   [H+N*8  .. H+N*24)  coords   N × 2 × f64 LE (sorted x,y pairs)
//!
//! Data section:
//!   [D      .. D+(N+1)*8)   offsets  (N+1) × i64 LE  (cumulative byte offsets)
//!   [B      .. EOF)         blobs    concatenated V2PointData records
//!                                    (22 bytes; legacy caches store 21)
//! ```

use buffa::{Message, MessageView};
use geo::Centroid;
use memmap2::Mmap;
use std::sync::Arc;
use zerocopy::byteorder::little_endian::{F64 as F64LE, I64 as I64LE, U32 as U32LE};
use zerocopy::{FromBytes, Immutable, IntoBytes, KnownLayout};

use crate::proto;

// ---------------------------------------------------------------------------
// Constants
// ---------------------------------------------------------------------------

pub const MAGIC: &[u8; 4] = b"RGEO";
pub const COMPAT_LEVEL_V2: u32 = 2;
const KDBH_MAGIC: &[u8; 4] = b"KDBH";
const KDBH_VERSION: u32 = 1;
const KDBH_HEADER_SIZE: usize = 32;
pub const V2_POINT_DATA_SIZE: usize = 22;
/// Size of a legacy point record written before the geo type byte was appended.
pub const V2_LEGACY_POINT_DATA_SIZE: usize = 21;

// ---------------------------------------------------------------------------
// V2PointData — on-disk point payload (22 bytes, little-endian)
// ---------------------------------------------------------------------------

/// On-disk point data: 5× u32 string IDs (LE) + weight + explicit geo type.
/// ID 0 means empty string.
///
/// Derives `FromBytes` + `IntoBytes` for zero-cost transmutation from/to
/// the mmap'd byte region.  `#[repr(C)]` guarantees the exact 22-byte
/// layout with no padding.
///
/// `geo_type` was appended to the original 21-byte record without bumping the
/// compat level; a 21-byte blob is parsed as [`V2PointDataV1`] with
/// `geo_type == 0` (unknown, fall back to `weight`).
#[derive(FromBytes, IntoBytes, KnownLayout, Immutable, Clone, Copy, Debug, Default)]
#[repr(C)]
pub struct V2PointData {
    pub name_id: U32LE,
    pub street_id: U32LE,
    pub house_number_id: U32LE,
    pub city_id: U32LE,
    pub region_id: U32LE,
    pub weight: u8,
    pub geo_type: u8,
}

impl V2PointData {
    /// Create an empty (all-zeros) point data.
    pub fn empty() -> Self {
        Self::default()
    }
}

/// A legacy 21-byte point record, written before `geo_type` was appended.
///
/// Parsed only to read older caches; [`From`] widens it to [`V2PointData`] with
/// an unknown (zero) geo type.
#[derive(FromBytes, IntoBytes, KnownLayout, Immutable, Clone, Copy, Debug, Default)]
#[repr(C)]
pub struct V2PointDataV1 {
    pub name_id: U32LE,
    pub street_id: U32LE,
    pub house_number_id: U32LE,
    pub city_id: U32LE,
    pub region_id: U32LE,
    pub weight: u8,
}

impl From<V2PointDataV1> for V2PointData {
    fn from(v1: V2PointDataV1) -> Self {
        V2PointData {
            name_id: v1.name_id,
            street_id: v1.street_id,
            house_number_id: v1.house_number_id,
            city_id: v1.city_id,
            region_id: v1.region_id,
            weight: v1.weight,
            geo_type: 0,
        }
    }
}

// ---------------------------------------------------------------------------
// IndexedZone — resolved zone ready for border tree insertion
// ---------------------------------------------------------------------------

#[derive(Clone, Debug)]
pub struct IndexedZone {
    pub name: String,
    pub zone_type: ZoneType,
    pub polygon: geo::MultiPolygon<f64>,
    /// Centroid of the polygon, precomputed at load. The forward geocoder
    /// returns it as the point for a zone hit; recomputing it per request would
    /// be O(vertices).
    pub centroid: geo::Point<f64>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ZoneType {
    Region = 1,
    Country = 2,
}

// ---------------------------------------------------------------------------
// Point — a single point read from the cache
// ---------------------------------------------------------------------------

/// A single point read from the cache, with its raw on-disk payload.
///
/// Coordinates are `lon`/`lat` in degrees; `data` holds the string IDs + weight.
/// Resolve strings via [`CacheFile::read_string`].
/// Location is the point's sorted KD-tree position — the index
/// [`CacheFile::read_coord`] and [`CacheFile::read_idx`] take.
#[derive(Clone, Copy, Debug)]
pub struct Point {
    /// Longitude in degrees (x axis).
    pub lon: f64,
    /// Latitude in degrees (y axis).
    pub lat: f64,
    /// Sorted KD-tree position — the index [`CacheFile::read_coord`] and
    /// [`CacheFile::read_idx`] take. Stored by the forward geocoder as a
    /// document's `cache_location` so the coordinates need not be duplicated
    /// into the index.
    pub location: u64,
    pub data: V2PointData,
}

// ---------------------------------------------------------------------------
// CacheFile — mmap'd v2 cache
// ---------------------------------------------------------------------------

/// An open, mmap'd v2 cache file.
///
/// The spatial index stays on disk; only the string offset index and zone data
/// are loaded into memory.
#[derive(Debug)]
pub struct CacheFile {
    mmap: Mmap,

    /// Locale the cache strings were generated for (e.g. `"ru"`, `"en"`).
    /// Empty when the cache was built with `--preferred-localization official`.
    pub locale: String,

    /// RFC3339 timestamp of when the cache was generated. Identifies the cache
    /// a persisted forward geocoder index was built from.
    pub date_created: String,

    // String resolution
    pub strings_index: Box<[U32LE]>, // id → byte offset into string data block
    pub strings_data_offset: usize,  // absolute position in the mmap'd file

    // Zone data
    pub zones: Arc<[IndexedZone]>,

    // KDBH spatial index layout
    pub num_points: usize,
    pub node_size: usize,
    pub idxs_offset: usize,         // absolute position of sorted indices
    pub coords_offset: usize,       // absolute position of sorted coords
    pub data_offsets_offset: usize, // absolute position of cumulative data offsets
    pub data_blobs_offset: usize,   // absolute position of concatenated blobs
}

// Helper: read a U32LE from mmap at the given offset.
#[inline]
fn read_u32le(mmap: &Mmap, offset: usize) -> U32LE {
    U32LE::read_from_bytes(&mmap[offset..offset + 4]).unwrap()
}

// Helper: read an I64LE from mmap at the given offset.
#[inline]
fn read_i64le(mmap: &Mmap, offset: usize) -> I64LE {
    I64LE::read_from_bytes(&mmap[offset..offset + 8]).unwrap()
}

impl CacheFile {
    /// Open and parse a v2 cache file via mmap.
    pub fn open(path: &str) -> Result<Self, Box<dyn std::error::Error>> {
        let file = std::fs::File::open(path)?;
        let mmap = unsafe { Mmap::map(&file)? };

        mmap.advise(memmap2::Advice::Random)?;

        // should be no-op in worst case, but positive performance gain in good cases. no harm enabling it
        if let Err(err) = mmap.advise(memmap2::Advice::HugePage) {
            log::info!("huge page not avalible: {err}; continuing without it");
        }

        let mut offset: usize = 0;

        // --- Verify magic bytes ---
        let magic = &mmap[offset..offset + 4];
        if magic != MAGIC {
            return Err(format!("invalid magic bytes: {magic:?}").into());
        }
        offset += 4;

        // --- Verify compatibility level ---
        let compat = read_u32le(&mmap, offset);
        if compat != COMPAT_LEVEL_V2 {
            return Err(format!(
                "expected v2 cache (compat level {}), got {}",
                COMPAT_LEVEL_V2, compat
            )
            .into());
        }
        offset += 4;

        // --- Read V2Header protobuf ---
        let header_size = read_u32le(&mmap, offset).get() as usize;
        offset += 4;

        let header =
            proto::cache_v2::V2Header::decode_from_slice(&mmap[offset..offset + header_size])?;
        offset += header_size;

        // --- Read CacheMetadata (manual protobuf decode for the 3-field message) ---
        let metadata_size = header.metadata_size as usize;
        let metadata = proto::cache_v1::CacheMetadata::decode_from_slice(
            &mmap[offset..offset + metadata_size],
        )?;
        log::info!(
            "cache metadata: version={} date_created={} locale={}",
            metadata.version,
            metadata.date_created,
            metadata.locale
        );
        let locale = metadata.locale.clone();
        let date_created = metadata.date_created.clone();
        offset += metadata_size;

        // --- Read string offset index into memory ---
        let strings_index_size = header.strings_index_size as usize;
        let num_strings = strings_index_size / 4;
        let mut strings_index = Vec::with_capacity(num_strings);
        for i in 0..num_strings {
            let base = offset + i * 4;
            strings_index.push(read_u32le(&mmap, base));
        }
        offset += strings_index_size;

        // --- Record string data block position (lazy reads) ---
        let strings_data_offset = offset;
        offset += header.strings_data_size as usize;

        // --- Read and parse zones section ---
        let zones_size = header.zones_size as usize;
        let zones_section =
            proto::cache_v2::V2ZonesSectionView::decode_view(&mmap[offset..offset + zones_size])?;
        let zones = parse_zones(&zones_section);
        offset += zones_size;

        // --- Parse KDBH header and pre-compute section offsets ---
        let kdbh_base = offset;

        // Verify KDBH magic
        let kdbh_magic = &mmap[kdbh_base..kdbh_base + 4];
        if kdbh_magic != KDBH_MAGIC {
            return Err(format!("invalid KDBH magic: {kdbh_magic:?}").into());
        }

        let kdbh_version = read_u32le(&mmap, kdbh_base + 4);
        if kdbh_version != KDBH_VERSION {
            return Err(format!(
                "unsupported KDBH version {} (want {})",
                kdbh_version, KDBH_VERSION
            )
            .into());
        }

        let node_size = read_i64le(&mmap, kdbh_base + 8).get() as usize;
        let num_points = read_i64le(&mmap, kdbh_base + 16).get() as usize;

        let idxs_offset = kdbh_base + KDBH_HEADER_SIZE;
        let coords_offset = idxs_offset + num_points * 8;
        let data_offsets_offset = coords_offset + num_points * 16;
        let data_blobs_offset = data_offsets_offset + (num_points + 1) * 8;

        Ok(Self {
            mmap,
            locale,
            date_created,
            strings_index: strings_index.into_boxed_slice(),
            strings_data_offset,
            zones: zones.into(),
            num_points,
            node_size,
            idxs_offset,
            coords_offset,
            data_offsets_offset,
            data_blobs_offset,
        })
    }

    // --- Low-level mmap reads (used by the KD-tree traversal) ---

    /// Size of the underlying cache file in bytes.
    pub fn cache_size(&self) -> usize {
        self.mmap.len()
    }

    /// End of the KDBH block: the byte after the last point payload.
    ///
    /// Anything at or past this offset is a trailing extension (for example the
    /// road graph section); readers that predate extensions stop before it.
    pub fn kdbh_end(&self) -> usize {
        let last_offset_pos = self.data_offsets_offset + self.num_points * 8;
        let payload_size = read_i64le(&self.mmap, last_offset_pos).get() as usize;
        self.data_blobs_offset + payload_size
    }

    /// Raw bytes of the mmap'd cache file.
    pub(crate) fn bytes(&self) -> &[u8] {
        &self.mmap
    }

    /// Read a single original-index value at sorted position `i`.
    #[inline]
    pub fn read_idx(&self, i: usize) -> I64LE {
        let pos = self.idxs_offset + i * 8;
        I64LE::read_from_bytes(&self.mmap[pos..pos + 8]).unwrap()
    }

    /// Read the (x, y) coordinate pair for sorted position `i`.
    #[inline]
    pub fn read_coord(&self, i: usize) -> (F64LE, F64LE) {
        let pos = self.coords_offset + i * 16;
        let x = F64LE::read_from_bytes(&self.mmap[pos..pos + 8]).unwrap();
        let y = F64LE::read_from_bytes(&self.mmap[pos + 8..pos + 16]).unwrap();
        (x, y)
    }

    /// Zero-copy view of the original indices for leaf range `[left, right]` inclusive.
    ///
    /// The byte-order element types have alignment 1, so the (un-aligned) mmap
    /// offsets are fine; the cast only needs an exact element count. Returning
    /// slices avoids the per-leaf `SmallVec` allocation and copy the traversal
    /// used to pay.
    #[inline]
    pub fn leaf_idxs(&self, left: usize, right: usize) -> &[I64LE] {
        let count = right - left + 1;
        let start = self.idxs_offset + left * 8;
        let bytes = &self.mmap[start..start + count * 8];
        <[I64LE] as FromBytes>::ref_from_bytes_with_elems(bytes, count)
            .expect("leaf index range within the cache")
    }

    /// Zero-copy view of the coordinates for leaf range `[left, right]` inclusive,
    /// as interleaved `(x, y)` pairs (`lon`, `lat`).
    #[inline]
    pub fn leaf_coords(&self, left: usize, right: usize) -> &[F64LE] {
        let count = (right - left + 1) * 2;
        let start = self.coords_offset + left * 16;
        let bytes = &self.mmap[start..start + count * 8];
        <[F64LE] as FromBytes>::ref_from_bytes_with_elems(bytes, count)
            .expect("leaf coordinate range within the cache")
    }

    /// Batch-read indices and coordinates for leaf range `[left, right]` inclusive.
    ///
    /// This is [`Self::leaf_idxs`] + [`Self::leaf_coords`] in one call; both
    /// borrowed slices point straight into the mmap, so the hot traversal pays
    /// no allocation or copy.
    #[inline]
    pub fn read_leaf(&self, left: usize, right: usize) -> (&[I64LE], &[F64LE]) {
        (self.leaf_idxs(left, right), self.leaf_coords(left, right))
    }

    /// Read the V2PointData blob for the point at original index `orig_idx`.
    /// Uses zerocopy [`FromBytes`] for zero-cost transmutation from the mmap'd bytes.
    #[inline]
    pub fn read_point_data(&self, orig_idx: usize) -> V2PointData {
        // Read offsets[orig_idx] and offsets[orig_idx+1] as two consecutive i64 LE values.
        let off_pos = self.data_offsets_offset + orig_idx * 8;
        let blob_start = read_i64le(&self.mmap, off_pos).get() as usize;
        let blob_end = read_i64le(&self.mmap, off_pos + 8).get() as usize;

        let blob_len = blob_end - blob_start;
        if blob_len == 0 {
            return V2PointData::empty();
        }

        let blob_pos = self.data_blobs_offset + blob_start;
        // Clamp to the mapped region so a corrupt/oversized offset cannot read
        // past the end of the file.
        let blob_end = (blob_pos + blob_len).min(self.mmap.len());
        let blob = &self.mmap[blob_pos..blob_end];
        let blob_len = blob.len();

        // Current records carry the geo type byte; legacy 21-byte records do not,
        // and widen to an unknown (zero) type so callers fall back to `weight`.
        if blob_len >= V2_POINT_DATA_SIZE {
            V2PointData::read_from_bytes(&blob[..V2_POINT_DATA_SIZE])
                .unwrap_or(V2PointData::default())
        } else if blob_len >= V2_LEGACY_POINT_DATA_SIZE {
            V2PointDataV1::read_from_bytes(&blob[..V2_LEGACY_POINT_DATA_SIZE])
                .map(V2PointData::from)
                .unwrap_or(V2PointData::default())
        } else {
            V2PointData::default()
        }
    }

    /// Read a null-terminated string from the string data block by its ID.
    /// ID 0 is the empty string.
    #[inline]
    pub fn read_string(&self, id: u32) -> String {
        if id == 0 {
            return String::new();
        }
        let start = self.strings_index[id as usize].get() as usize;
        let pos = self.strings_data_offset + start;

        // Scan for null terminator (strings are at most ~500 bytes)
        let end = self.mmap[pos..].iter().position(|&b| b == 0).unwrap_or(512);
        String::from_utf8_lossy(&self.mmap[pos..pos + end]).into_owned()
    }

    /// Read the point at sorted KD-tree position `i`, without resolving any
    /// strings. Reads from the mmap on demand; use [`Self::read_string`] on the
    /// returned [`V2PointData`] IDs.
    ///
    /// This is the unit of work the forward geocoder parallelizes its document
    /// building over.
    #[inline]
    pub fn point_at(&self, i: usize) -> Point {
        let orig_idx = self.read_idx(i).get() as usize;
        let (x, y) = self.read_coord(i);
        Point {
            lon: x.get(),
            lat: y.get(),
            location: i as u64,
            data: self.read_point_data(orig_idx),
        }
    }
}

/// Convert proto geometry types to geo::MultiPolygon.
fn parse_zones(section: &proto::cache_v2::V2ZonesSectionView) -> Vec<IndexedZone> {
    let mut zones = Vec::with_capacity(section.blobs.len());

    for blob in &section.blobs {
        let zone_type = match blob.zone_type {
            1 => ZoneType::Region,
            2 => ZoneType::Country,
            _ => continue,
        };

        for zone in &blob.zones {
            let polygon = convert_multi_polygon(Some(&zone.multi_polygon));
            // A degenerate polygon has no centroid; fall back to the origin so
            // the zone can still be returned (its name carries the meaning).
            let centroid = polygon
                .centroid()
                .unwrap_or_else(|| geo::Point::new(0.0, 0.0));
            zones.push(IndexedZone {
                name: zone.name.into(),
                zone_type,
                polygon,
                centroid,
            });
        }
    }

    zones.shrink_to_fit();

    zones
}

/// Convert a proto MultiPolygon to geo::MultiPolygon.
fn convert_multi_polygon(mp: Option<&proto::cache_v2::MultiPolygonView>) -> geo::MultiPolygon<f64> {
    let mp = match mp {
        Some(m) => m,
        None => return geo::MultiPolygon::new(vec![]),
    };

    let polygons: Vec<geo::Polygon<f64>> = mp
        .polygons
        .iter()
        .map(|p| {
            let rings: Vec<geo::LineString<f64>> = p
                .rings
                .iter()
                .map(|r| {
                    let coords: Vec<geo::Coord<f64>> = r
                        .points
                        .iter()
                        .map(|ll| geo::Coord {
                            x: ll.lon as f64,
                            y: ll.lat as f64,
                        })
                        .collect();
                    geo::LineString::new(coords)
                })
                .collect();

            let exterior = rings
                .first()
                .cloned()
                .unwrap_or_else(|| geo::LineString::new(vec![]));
            let interiors = rings.iter().skip(1).cloned().collect();
            geo::Polygon::new(exterior, interiors)
        })
        .collect();

    geo::MultiPolygon::new(polygons)
}
