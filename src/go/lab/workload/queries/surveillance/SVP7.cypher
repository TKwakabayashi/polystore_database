MATCH (p0:PersonId {stakeholder: $s, code: $p})<-[:CONTAINS]-(x1:PersonIdSet)-[:CONTAINS]->(p1:PersonId), (x1)-[g1:WAS_GENERATED_BY]->(:PersonIdentification)
WHERE p1.id <> p0.id AND g1.time >= $t0 AND g1.time < $t1
MATCH (p1)<-[:CONTAINS]-(x2:PersonIdSet)-[:CONTAINS]->(p2:PersonId), (x2)-[g2:WAS_GENERATED_BY]->(:PersonIdentification)
WHERE p2.id <> p1.id AND p2.id <> p0.id AND g2.time >= g1.time AND g2.time < $t1
MATCH (x1)-[:WAS_DERIVED_FROM]->(i1:Image)
MATCH (x2)-[:WAS_DERIVED_FROM]->(i2:Image)
RETURN p1.code AS hop1, g1.time AS time1, i1.id AS image1, i1.data AS data1, p2.code AS hop2, g2.time AS time2, i2.id AS image2, i2.data AS data2
ORDER BY time1, time2, hop1, hop2
