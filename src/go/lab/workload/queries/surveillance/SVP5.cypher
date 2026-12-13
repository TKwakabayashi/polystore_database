MATCH (:Camera {id: $camera})<-[:WAS_ASSOCIATED_WITH]-(:Capture)<-[g:WAS_GENERATED_BY]-(i:Image)
WHERE g.time >= $t0 AND g.time < $t1
RETURN g.time AS time, i.id AS image, i.data AS data
ORDER BY time
