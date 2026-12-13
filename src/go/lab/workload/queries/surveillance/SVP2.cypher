MATCH (:PersonId {stakeholder: $s, code: $p})<-[:CONTAINS]-(ids:PersonIdSet)-[g:WAS_GENERATED_BY]->(:PersonIdentification)
WHERE g.time >= $t0 AND g.time < $t1
MATCH (ids)-[:WAS_DERIVED_FROM]->(i:Image)-[:WAS_GENERATED_BY]->(:Capture)-[:WAS_ASSOCIATED_WITH]->(c:Camera)
RETURN g.time AS time, c.id AS camera, i.id AS image, i.data AS data
ORDER BY time
