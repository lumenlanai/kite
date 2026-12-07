-- KEYS: session hash, dirty zset, owner set. ARGV: epoch, rev, prev,
-- absolute, complete-start, now-ms, ttl-seconds, add-count, add pairs, set-count, set pairs.
local function cmp(a,b)
  if #a ~= #b then return #a < #b and -1 or 1 end
  if a == b then return 0 end
  return a < b and -1 or 1
end
local function uint(s)
  return s == '0' or (string.match(s, '^[1-9][0-9]*$') ~= nil)
end
local function add(a,b)
  local carry,out=0,''
  local i,j=#a,#b
  while i>0 or j>0 or carry>0 do
    local x=i>0 and tonumber(string.sub(a,i,i)) or 0
    local y=j>0 and tonumber(string.sub(b,j,j)) or 0
    local n=x+y+carry
    out=tostring(n%10)..out; carry=math.floor(n/10); i=i-1; j=j-1
  end
  return out
end
local ep,rev,prev=ARGV[1],ARGV[2],ARGV[3]
if not uint(rev) or rev=='0' or not uint(prev) then return redis.error_reply('invalid revision') end
local curEp=redis.call('HGET',KEYS[1],'ep')
local cur=redis.call('HGET',KEYS[1],'rev') or '0'
local same=curEp==ep
local absolute=ARGV[4]=='1' or not same
if same and cmp(rev,cur)<=0 then return 0 end
if absolute and ARGV[5]~='1' then return -1 end
if same and not absolute and prev~=cur then return -1 end
local n=tonumber(ARGV[8]); local pos=9; local increments={}; local sets={}; local seen={}
if not n or n<0 or n>128 then return redis.error_reply('invalid fields') end
for i=1,n do
  local name,value=ARGV[pos],ARGV[pos+1]; pos=pos+2
  if not name or not value or seen[name] or not uint(value) then return redis.error_reply('invalid increment') end
  seen[name]=true
  if not absolute then
    local old=redis.call('HGET',KEYS[1],'f:'..name) or '0'
    if not uint(old) or cmp(add(old,value),'9223372036854775807')>0 then return redis.error_reply('counter overflow') end
  end
  increments[#increments+1]={name,value}
end
local m=tonumber(ARGV[pos]); pos=pos+1
if not m or m<0 or m>128 or n+m>128 then return redis.error_reply('invalid fields') end
for i=1,m do
  local name,value=ARGV[pos],ARGV[pos+1];pos=pos+2
  if not name or not value or seen[name] or not string.match(value,'^-?[0-9]+$') then return redis.error_reply('invalid set') end
  seen[name]=true; sets[#sets+1]={name,value}
end
if not absolute then
  local count=redis.call('HLEN',KEYS[1])
  for name,_ in pairs(seen) do if redis.call('HEXISTS',KEYS[1],'f:'..name)==0 then count=count+1 end end
  if count>134 then return -1 end
end
if not same then redis.call('DEL',KEYS[1]) end
if absolute then
  for _,name in ipairs(redis.call('HKEYS',KEYS[1])) do
    if string.sub(name,1,2)=='f:' then redis.call('HDEL',KEYS[1],name) end
  end
else
  for _,field in ipairs(increments) do redis.call('HINCRBY',KEYS[1],'f:'..field[1],field[2]) end
end
for _,field in ipairs(sets) do redis.call('HSET',KEYS[1],'f:'..field[1],field[2]) end
redis.call('HSET',KEYS[1],'ep',ep,'rev',rev,'fin','0','ts',ARGV[6])
if not same then redis.call('HSET',KEYS[1],'sr','0','fl','0') end
redis.call('ZADD',KEYS[2],'NX',ARGV[6],KEYS[1])
redis.call('SADD',KEYS[3],KEYS[1])
redis.call('EXPIRE',KEYS[1],ARGV[7])
redis.call('EXPIRE',KEYS[3],ARGV[7])
return 1
