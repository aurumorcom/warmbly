import Request from "../../Request";

export interface ResolvedContactSocial {
    handle: string;
    url: string;
}

// Resolve an ambiguous YouTube link (youtu.be, /watch, /shorts) via the backend oEmbed helper.
export default async function resolveContactSocial(channel: "youtube", raw: string): Promise<ResolvedContactSocial> {
    return Request<ResolvedContactSocial>({
        method: "POST",
        url: "/contacts/social/resolve",
        data: { channel, raw },
        authorization: true,
    });
}
