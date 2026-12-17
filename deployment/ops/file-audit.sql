-- Read-only. Age and absence of references do not authorize deleting files.
BEGIN READ ONLY;
SET LOCAL statement_timeout = '30s';
SELECT count(*) AS pending,
 count(*) FILTER (WHERE started_at < now() - interval '24 hours') AS pending_over_24h,
 min(started_at) AS oldest_reservation
FROM upload_reservation;
WITH referenced(id) AS (
 SELECT media_id FROM member UNION SELECT media_id FROM feed
 UNION SELECT media_id FROM event UNION SELECT logo FROM club
 UNION SELECT media_id FROM club_photo UNION SELECT media_id FROM default_media
)
SELECT count(*) AS images,
 count(*) FILTER (WHERE r.id IS NULL) AS images_without_current_link
FROM mediafile i LEFT JOIN referenced r ON i.id=r.id;
SELECT count(*) AS videos, count(*) FILTER (WHERE current IS TRUE) AS active_videos,
 count(*) FILTER (WHERE key IS NULL OR key = '') AS videos_without_key
FROM main_video;
SELECT count(*) AS documents, count(*) FILTER (WHERE key IS NULL OR key = '') AS documents_without_key
FROM document;
COMMIT;
