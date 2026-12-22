#!/usr/bin/env python3
"""Regenerate internal/mms/carriers.json from mobile-broadband-provider-info.

The upstream database is dedicated to the public domain:
https://gitlab.gnome.org/GNOME/mobile-broadband-provider-info

Usage: update-mms-settings.py serviceproviders.xml > internal/mms/carriers.json
"""
import json
import sys
import xml.etree.ElementTree as ElementTree

entries = []
for provider in ElementTree.parse(sys.argv[1]).getroot().iter("provider"):
    networks = sorted({n.get("mcc") + n.get("mnc") for n in provider.iter("network-id")})
    for apn in provider.iter("apn"):
        mmsc = (apn.findtext("mmsc") or "").strip()
        if not networks or not mmsc.startswith(("http://", "https://")):
            continue
        entry = {"networks": networks, "apn": apn.get("value"), "mmsc": mmsc}
        proxy = (apn.findtext("mmsproxy") or "").strip()
        if proxy:
            entry["proxy"] = proxy
        if entry not in entries:
            entries.append(entry)
print("[\n" + ",\n".join(json.dumps(e, separators=(",", ":")) for e in entries) + "\n]")
