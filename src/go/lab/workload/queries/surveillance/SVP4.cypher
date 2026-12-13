MATCH (:PersonId {stakeholder: $s, code: $p})<-[:CONTAINS]-(:PersonIdSet)-[:WAS_DERIVED_FROM]->(i:Image)
RETURN i.id AS image, i.data AS data
ORDER BY image
