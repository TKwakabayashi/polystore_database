MATCH (i:Image)-[g:WAS_GENERATED_BY]->(:Capture)
WHERE g.time >= $t0 AND g.time < $t1
WITH i, size(i.data) AS bytes
WHERE bytes > $size
RETURN i.id AS image, bytes
ORDER BY image
