-- KEYS: session hash, dirty zset. ARGV: epoch, rev, final, final-ttl.
-- Exact epoch AND revision: a late mark may not consume a newer or reset epoch.
if redis.call('HGET',KEYS[1],'ep')~=ARGV[1] or redis.call('HGET',KEYS[1],'rev')~=ARGV[2] then return 0 end
redis.call('HSET',KEYS[1],'fl',ARGV[2])
if ARGV[3]=='1' then
  redis.call('HSET',KEYS[1],'fin','1','sr',ARGV[2])
  redis.call('EXPIRE',KEYS[1],ARGV[4])
end
redis.call('ZREM',KEYS[2],KEYS[1])
return 1
