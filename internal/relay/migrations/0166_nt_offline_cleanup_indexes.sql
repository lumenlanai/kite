-- Applied with physical-index checks to recover interrupted / concurrent DDL.
ALTER TABLE notifications ADD INDEX nt_offline_cleanup (type,category,id), ALGORITHM=INPLACE, LOCK=NONE;
ALTER TABLE notify_business_notifications ADD INDEX nt_offline_cleanup (type,category,id), ALGORITHM=INPLACE, LOCK=NONE;
