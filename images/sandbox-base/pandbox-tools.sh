# Image-specific shell projection of the canonical immutable process profile.
if [ -r /run/pandbox/tool-profile/process-profile.sh ]; then
    . /run/pandbox/tool-profile/process-profile.sh
else
    . /opt/pandbox/runtime/process-profile.sh
fi
