MATCH (i:Image {id: $image})
RETURN i.id AS image, i.data AS data
