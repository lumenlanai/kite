ALTER TABLE machine_upgrade_waiting
    ADD COLUMN wait_reasons JSON NULL,
    ADD COLUMN last_wait_reasons JSON NULL;
