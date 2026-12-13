package workload

import "polystore_database/src/go/data/migrate"

// surveillance: the W3C PROV provenance graph of wide-area camera surveillance (exp_surceyrance; surveillance_sf1 is
// 1 day, surveillance_sf28 28 days with 42,538 images). Image.data is the heavy property (a PNG of about 98 KB,
// type bytes); every workload moves only it, so the placements differ in where the images are read from.
// P* return images, C* are the same paths without images (controls), S3 reads every image of a time window.
// The parameters are for surveillance_sf28: S1/P010 is the person identified most (288 times), S3/P071 a median
// one (144); identification times are UTC datetimes. Queries that pass an image as a parameter (tamper and
// duplicate checks) are left out: parameters are substituted as literals, which cannot carry bytes.

var surveillanceWorkloads = map[string]Workload{
	"SVP1": {DefineWorkloadSVP1, traitsSVP1},
	"SVP2": {DefineWorkloadSVP2, traitsSVP2},
	"SVC1": {DefineWorkloadSVC1, traitsSVC1},
	"SVP3": {DefineWorkloadSVP3, traitsSVP3},
	"SVP4": {DefineWorkloadSVP4, traitsSVP4},
	"SVP5": {DefineWorkloadSVP5, traitsSVP5},
	"SVP6": {DefineWorkloadSVP6, traitsSVP6},
	"SVP7": {DefineWorkloadSVP7, traitsSVP7},
	"SVC2": {DefineWorkloadSVC2, traitsSVC2},
	"SVS3": {DefineWorkloadSVS3, traitsSVS3},
}

// svImage is the only property moved: the image bytes.
var svImage = node("Image", "data")

// svWindow is a person's identifications in a time window (the whole 28 days by default).
func svWindow() map[string]string {
	return map[string]string{"s": "S1", "p": "P010", "t0": "2026-01-01T00:00:00Z", "t1": "2026-01-29T00:00:00Z"}
}

var traitsSVP1 = Traits{
	Purpose: "Fetching one image by key: the cost of reading one large value outside Neo4j",
	Anchor:  AnchorUniqueKey,
	Hops:    "0",
	FanOut:  FanLow,
	Roles:   map[Role][]string{RoleAnchor: {"i.id"}, RolePayload: {"i.data"}},
}

// SVP1: one evidence image by its key.
func DefineWorkloadSVP1(mode migrate.MigrationMode, isMigration bool) (string, map[string]string, []migrate.MigrationConfig) {
	return query("surveillance", "SVP1"), map[string]string{"image": "image_S3_C04_20260117T142000"},
		migs(mode, isMigration, svImage)
}

var traitsSVP2 = Traits{
	Purpose: "A person's trajectory with its images: images as an output column of a 5-hop path",
	Anchor:  AnchorUniqueKey,
	Hops:    "5",
	FanOut:  FanMid,
	Roles: map[Role][]string{
		RoleEdge:      {"g.time"},
		RoleGroupSort: {"g.time"},
		RolePayload:   {"i.data"},
	},
}

// SVP2: a person's identifications in a time window, in time order, with camera and image.
func DefineWorkloadSVP2(mode migrate.MigrationMode, isMigration bool) (string, map[string]string, []migrate.MigrationConfig) {
	return query("surveillance", "SVP2"), svWindow(), migs(mode, isMigration, svImage)
}

var traitsSVC1 = Traits{
	Purpose: "Control of SVP2: the same trajectory without images",
	Anchor:  AnchorUniqueKey,
	Hops:    "5",
	FanOut:  FanMid,
	Roles: map[Role][]string{
		RoleEdge:      {"g.time"},
		RoleGroupSort: {"g.time"},
		RoleOutput:    {"i.id"},
	},
}

// SVC1: SVP2 without the image bytes.
func DefineWorkloadSVC1(mode migrate.MigrationMode, isMigration bool) (string, map[string]string, []migrate.MigrationConfig) {
	return query("surveillance", "SVC1"), svWindow(), migs(mode, isMigration, svImage)
}

var traitsSVP3 = Traits{
	Purpose: "An audit of one identification: its provenance (image, capture, camera, stakeholder, identifier) and image",
	Anchor:  AnchorUniqueKey,
	Hops:    "6",
	FanOut:  FanLow,
	Roles: map[Role][]string{
		RoleAnchor:  {"ids.id"},
		RoleOutput:  {"ids.ids", "g.time", "s.name", "r.method"},
		RolePayload: {"i.data"},
	},
}

// SVP3: where an identification came from, with its image.
func DefineWorkloadSVP3(mode migrate.MigrationMode, isMigration bool) (string, map[string]string, []migrate.MigrationConfig) {
	return query("surveillance", "SVP3"), map[string]string{"idset": "person_ids_S3_C04_20260117T142000"},
		migs(mode, isMigration, svImage)
}

var traitsSVP4 = Traits{
	Purpose: "A disclosure request: every image of one person, sorted by key (the most image bytes per path)",
	Anchor:  AnchorUniqueKey,
	Hops:    "2",
	FanOut:  FanMid,
	Roles: map[Role][]string{
		RoleGroupSort: {"i.id"},
		RolePayload:   {"i.data"},
	},
}

// SVP4: all images in which stakeholder s identified person p.
func DefineWorkloadSVP4(mode migrate.MigrationMode, isMigration bool) (string, map[string]string, []migrate.MigrationConfig) {
	return query("surveillance", "SVP4"), map[string]string{"s": "S1", "p": "P010"}, migs(mode, isMigration, svImage)
}

var traitsSVP5 = Traits{
	Purpose: "A camera's footage in a time window: many images from one high-degree vertex",
	Anchor:  AnchorUniqueKey,
	Hops:    "2",
	FanOut:  FanMid,
	Roles: map[Role][]string{
		RoleEdge:      {"g.time"},
		RoleGroupSort: {"g.time"},
		RolePayload:   {"i.data"},
	},
}

// SVP5: one camera's images in a time window (one day by default), in time order.
func DefineWorkloadSVP5(mode migrate.MigrationMode, isMigration bool) (string, map[string]string, []migrate.MigrationConfig) {
	params := map[string]string{"camera": "camera_S1_C01", "t0": "2026-01-15T12:00:00Z", "t1": "2026-01-16T12:00:00Z"}
	return query("surveillance", "SVP5"), params, migs(mode, isMigration, svImage)
}

var traitsSVP6 = Traits{
	Purpose: "After losing a person: the next n images of the camera that saw them last (images after a Top-k)",
	Anchor:  AnchorUniqueKey,
	Hops:    "5",
	TopK:    1,
	FanOut:  FanMid,
	Roles: map[Role][]string{
		RoleEdge:      {"g.time", "g2.time"},
		RoleGroupSort: {"g.time", "g2.time"},
		RoleOutput:    {"x.ids"},
		RolePayload:   {"i.data"},
	},
}

// SVP6: the person's last identification before t, then the camera's next n images and who is in them.
func DefineWorkloadSVP6(mode migrate.MigrationMode, isMigration bool) (string, map[string]string, []migrate.MigrationConfig) {
	params := map[string]string{"s": "S3", "p": "P071", "t": "2026-01-15T12:00:00Z", "n": "5"}
	return query("surveillance", "SVP6"), params, migs(mode, isMigration, svImage)
}

var traitsSVP7 = Traits{
	Purpose: "Time-respecting 2-step contact chains with both evidence images (images of a fanned-out result)",
	Anchor:  AnchorUniqueKey,
	Hops:    "4",
	FanOut:  FanMid,
	Roles: map[Role][]string{
		RoleEdge:      {"g1.time", "g2.time"},
		RoleGroupSort: {"g1.time", "g2.time", "p1.code", "p2.code"},
		RolePayload:   {"i1.data", "i2.data"},
	},
}

// svChain is a contact-chain window (one day by default).
func svChain() map[string]string {
	return map[string]string{"s": "S1", "p": "P010", "t0": "2026-01-15T00:00:00Z", "t1": "2026-01-16T00:00:00Z"}
}

// SVP7: who met the person, then whom they met later, inside [t0, t1), with the images of both meetings.
func DefineWorkloadSVP7(mode migrate.MigrationMode, isMigration bool) (string, map[string]string, []migrate.MigrationConfig) {
	return query("surveillance", "SVP7"), svChain(), migs(mode, isMigration, svImage)
}

var traitsSVC2 = Traits{
	Purpose: "Control of SVP7: the same contact chains without images",
	Anchor:  AnchorUniqueKey,
	Hops:    "4",
	FanOut:  FanMid,
	Roles: map[Role][]string{
		RoleEdge:      {"g1.time", "g2.time"},
		RoleGroupSort: {"g1.time", "g2.time", "p1.code", "p2.code"},
	},
}

// SVC2: SVP7 without the images.
func DefineWorkloadSVC2(mode migrate.MigrationMode, isMigration bool) (string, map[string]string, []migrate.MigrationConfig) {
	return query("surveillance", "SVC2"), svChain(), migs(mode, isMigration, svImage)
}

var traitsSVS3 = Traits{
	Purpose: "Images over a size threshold in a time window: a condition computed from every image read",
	Anchor:  AnchorEdge,
	Hops:    "1",
	FanOut:  FanHigh,
	Roles: map[Role][]string{
		RoleEdge:     {"g.time"},
		RoleEndpoint: {"i.data"},
	},
}

// SVS3: images larger than size bytes taken in a time window (one day by default).
func DefineWorkloadSVS3(mode migrate.MigrationMode, isMigration bool) (string, map[string]string, []migrate.MigrationConfig) {
	params := map[string]string{"t0": "2026-01-15T00:00:00Z", "t1": "2026-01-16T00:00:00Z", "size": "98994"}
	return query("surveillance", "SVS3"), params, migs(mode, isMigration, svImage)
}
