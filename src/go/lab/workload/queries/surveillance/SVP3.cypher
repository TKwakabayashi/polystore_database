MATCH (ids:PersonIdSet {id: $idset})-[:WAS_DERIVED_FROM]->(i:Image)-[g:WAS_GENERATED_BY]->(:Capture)-[:WAS_ASSOCIATED_WITH]->(c:Camera)-[:ACTED_ON_BEHALF_OF]->(s:Stakeholder)
MATCH (ids)-[:WAS_GENERATED_BY]->(:PersonIdentification)-[:WAS_ASSOCIATED_WITH]->(r:Identifier)
RETURN ids.ids AS ids, g.time AS time, c.id AS camera, s.name AS stakeholder, r.method AS method, i.id AS image, i.data AS data
