#!/usr/bin/env python3
"""Verify an existing storage filesystem is on a physical disk separate from root."""
import argparse
import json
import subprocess


def physical_disks(devices):
    disks = set()
    for device in devices:
        if device['type'] == 'disk':
            disks.add(device['name'])
        disks.update(physical_disks(device.get('children', [])))
    return disks


def assess(root, storage, uuid):
    disks, root_disks = physical_disks(storage), physical_disks(root)
    if not disks or not root_disks or disks & root_disks:
        raise ValueError('Storage must be on a verified physical disk separate from root/etcd')
    if len(storage) != 1 or storage[0].get('uuid') != uuid or storage[0].get('fstype') not in ('ext4', 'xfs'):
        raise ValueError('Expected exactly the configured existing ext4/xfs filesystem UUID')


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('uuid')
    args = parser.parse_args()
    root = subprocess.check_output(['findmnt', '-n', '-o', 'SOURCE', '/'], text=True).strip()
    def topology(device):
        return json.loads(subprocess.check_output(['lsblk', '--inverse', '--json', '--paths',
                          '--output', 'NAME,TYPE,UUID,FSTYPE', device], text=True))['blockdevices']
    assess(topology(root), topology('/dev/disk/by-uuid/' + args.uuid), args.uuid)
    print('Existing storage UUID and physical separation from root verified; no formatting performed.')


if __name__ == '__main__':
    main()
