-- Schema v11: one Enable Banking application per account holder.
CREATE UNIQUE INDEX eb_apps_owner ON eb_apps (owner COLLATE NOCASE);
