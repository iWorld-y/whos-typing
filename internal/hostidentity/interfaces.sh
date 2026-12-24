{
    command ip -o addr show || /sbin/ip -o addr show || command ifconfig || /sbin/ifconfig || {
        for a in $(command hostname -I); do printf 'inet %s\n' "$a"; done;
        if [ -r /proc/net/fib_trie ]; then
            command awk '/\/32 host LOCAL/ { print "inet " a } { a=$NF }' /proc/net/fib_trie;
        fi;
        if [ -r /proc/net/if_inet6 ]; then
            command awk '{ printf "inet6 %s", substr($1,1,4); for(i=5;i<=29;i+=4) printf ":%s", substr($1,i,4); print "" }' /proc/net/if_inet6;
        fi;
    };
} 2>/dev/null | LC_ALL=C command awk '{
    for(i=1;i<NF;i++) if($i=="inet"||$i=="inet6"){
        a=$(i+1); sub(/^addr:/,"",a); sub(/[\/%].*$/,"",a);
        if(a~/^[0-9A-Fa-f:.]+$/&&!seen[a]++&&++n<=64) print a
    }
}' 2>/dev/null
