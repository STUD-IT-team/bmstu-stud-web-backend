CREATE TABLE goose_db_version (id serial PRIMARY KEY, version_id bigint NOT NULL, is_applied boolean NOT NULL, tstamp timestamp DEFAULT now());
INSERT INTO goose_db_version(version_id,is_applied) SELECT i,true FROM generate_series(0,7) i;
INSERT INTO mediafile (name,key) VALUES ('default','файлы/$2a$10$ raw +?#%.png'),('unused','unused');
INSERT INTO default_media (media_id) VALUES (1);
INSERT INTO member (hash_password,login,media_id,is_admin) VALUES
 (decode(repeat('00ff',30),'hex'),'fixture',1,true),(decode(repeat('fe01',30),'hex'),'second',1,false);
INSERT INTO club (id,name,logo) VALUES (0,'root',1);
INSERT INTO club (name,logo,parent_id) VALUES ('linked',1,0);
INSERT INTO event (title,description,prompt,media_id,date,created_at,created_by,club_id,main_org,reg_open_date)
 VALUES ('Тест','body','prompt',1,'2026-12-31 23:59:59.123456','2026-08-31',1,1,2,'2026-12-01 03:00:00');
INSERT INTO category(name) VALUES ('fixture');
INSERT INTO document(name,key,club_id,category_id) VALUES ('fixture','a b.pdf',0,1);
INSERT INTO main_video(name,key,club_id,current) VALUES ('a','v.mp4',0,true),('b','v.mp4',1,NULL),('c','old.mp4',0,false);
SELECT setval('mediafile_id_seq', 44, false);
