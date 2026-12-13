MATCH (:PersonId {stakeholder: $s, code: $p})<-[:CONTAINS]-(ids:PersonIdSet)-[g:WAS_GENERATED_BY]->(:PersonIdentification)
WHERE g.time < $t
WITH ids, g.time AS last ORDER BY last DESC LIMIT 1
MATCH (ids)-[:WAS_DERIVED_FROM]->(:Image)-[:WAS_GENERATED_BY]->(:Capture)-[:WAS_ASSOCIATED_WITH]->(c:Camera)
MATCH (c)<-[:WAS_ASSOCIATED_WITH]-(:Capture)<-[g2:WAS_GENERATED_BY]-(i:Image)
WHERE g2.time > last
WITH i, g2.time AS time ORDER BY time LIMIT $n
MATCH (i)<-[:WAS_DERIVED_FROM]-(x:PersonIdSet)
RETURN time, i.id AS image, x.ids AS persons, i.data AS data
ORDER BY time
